package crypto

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/ripemd160"
)

const (
	base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	HiveChainID    = "beeab0de00000000000000000000000000000000000000000000000000000000"
)

// Base58Encode encodes a byte slice into a Base58 string.
func Base58Encode(input []byte) string {
	x := new(big.Int).SetBytes(input)
	base := big.NewInt(58)
	zero := big.NewInt(0)
	mod := new(big.Int)
	var result []byte
	for x.Cmp(zero) > 0 {
		x.DivMod(x, base, mod)
		result = append(result, base58Alphabet[mod.Int64()])
	}
	for _, b := range input {
		if b == 0x00 {
			result = append(result, base58Alphabet[0])
		} else {
			break
		}
	}
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
	return string(result)
}

type Transaction struct {
	RefBlockNum    uint16            `json:"ref_block_num"`
	RefBlockPrefix uint32            `json:"ref_block_prefix"`
	Expiration     string            `json:"expiration"`
	Operations     []json.RawMessage `json:"operations"`
	Extensions     []any             `json:"extensions"`
	Signatures     []string          `json:"signatures"`
}

// Asset accepts both Hive's legacy "1.000 HIVE" representation and the
// appbase representation used by current client libraries.
type Asset string

func (a *Asset) UnmarshalJSON(data []byte) error {
	var legacy string
	if err := json.Unmarshal(data, &legacy); err == nil {
		*a = Asset(legacy)
		return nil
	}

	var appbase struct {
		Amount    string `json:"amount"`
		Precision uint8  `json:"precision"`
		NAI       string `json:"nai"`
	}
	if err := json.Unmarshal(data, &appbase); err == nil && appbase.Amount != "" {
		formatted, err := formatAppbaseAsset(appbase.Amount, appbase.Precision, appbase.NAI)
		if err != nil {
			return err
		}
		*a = Asset(formatted)
		return nil
	}

	var appbaseArray []json.RawMessage
	if err := json.Unmarshal(data, &appbaseArray); err == nil && len(appbaseArray) == 3 {
		var amount, nai string
		var precision uint8
		if err := json.Unmarshal(appbaseArray[0], &amount); err != nil {
			return fmt.Errorf("invalid appbase asset amount: %w", err)
		}
		if err := json.Unmarshal(appbaseArray[1], &precision); err != nil {
			return fmt.Errorf("invalid appbase asset precision: %w", err)
		}
		if err := json.Unmarshal(appbaseArray[2], &nai); err != nil {
			return fmt.Errorf("invalid appbase asset NAI: %w", err)
		}
		formatted, err := formatAppbaseAsset(amount, precision, nai)
		if err != nil {
			return err
		}
		*a = Asset(formatted)
		return nil
	}

	return fmt.Errorf("invalid asset: %s", data)
}

func (a Asset) String() string {
	return string(a)
}

func formatAppbaseAsset(amount string, precision uint8, nai string) (string, error) {
	symbols := map[string]string{
		"@@000000013": "HBD",
		"@@000000021": "HIVE",
		"@@000000037": "VESTS",
	}
	symbol, ok := symbols[nai]
	if !ok {
		return "", fmt.Errorf("unsupported asset NAI: %s", nai)
	}

	value, err := strconv.ParseInt(amount, 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid appbase asset amount %q: %w", amount, err)
	}
	scale := int64(1)
	for range precision {
		scale *= 10
	}

	sign := ""
	if value < 0 {
		sign = "-"
		value = -value
	}
	if precision == 0 {
		return fmt.Sprintf("%s%d %s", sign, value, symbol), nil
	}
	return fmt.Sprintf("%s%d.%0*d %s", sign, value/scale, precision, value%scale, symbol), nil
}

func (tx *Transaction) Serialize() ([]byte, error) {
	var buf bytes.Buffer

	if err := binary.Write(&buf, binary.LittleEndian, tx.RefBlockNum); err != nil {
		return nil, err
	}

	if err := binary.Write(&buf, binary.LittleEndian, tx.RefBlockPrefix); err != nil {
		return nil, err
	}

	t, err := time.Parse("2006-01-02T15:04:05", tx.Expiration)
	if err != nil {
		return nil, fmt.Errorf("invalid expiration time format: %w", err)
	}
	expUnix := uint32(t.Unix())
	if err := binary.Write(&buf, binary.LittleEndian, expUnix); err != nil {
		return nil, err
	}

	writeVarint(&buf, uint64(len(tx.Operations)))
	for _, rawOp := range tx.Operations {
		opName, opBody, err := ParseOperation(rawOp)
		if err != nil {
			return nil, err
		}

		opBytes, err := serializeOperation(opName, opBody)
		if err != nil {
			return nil, fmt.Errorf("failed to serialize operation %s: %w", opName, err)
		}
		buf.Write(opBytes)
	}

	buf.WriteByte(0)

	return buf.Bytes(), nil
}

// ParseOperation normalizes both legacy tuple operations and appbase object
// operations to a bare operation name and JSON body.
func ParseOperation(rawOp json.RawMessage) (string, json.RawMessage, error) {
	var tuple []json.RawMessage
	if err := json.Unmarshal(rawOp, &tuple); err == nil && len(tuple) == 2 {
		var opName string
		if err := json.Unmarshal(tuple[0], &opName); err == nil {
			return strings.TrimSuffix(opName, "_operation"), tuple[1], nil
		}
	}

	var object struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(rawOp, &object); err == nil && object.Type != "" && len(object.Value) > 0 {
		return strings.TrimSuffix(object.Type, "_operation"), object.Value, nil
	}

	return "", nil, errors.New("invalid operation format (expected [name, body] or {type, value})")
}

func writeVarint(buf *bytes.Buffer, val uint64) {
	varintBuf := make([]byte, binary.MaxVarintLen64)
	n := binary.PutUvarint(varintBuf, val)
	buf.Write(varintBuf[:n])
}

func serializeString(buf *bytes.Buffer, s string) {
	writeVarint(buf, uint64(len(s)))
	buf.WriteString(s)
}

func serializeAsset(buf *bytes.Buffer, assetStr string) error {
	parts := strings.Fields(assetStr)
	if len(parts) != 2 {
		return fmt.Errorf("invalid asset format: %s", assetStr)
	}
	val, err := strconv.ParseFloat(parts[0], 64)
	if err != nil {
		return fmt.Errorf("invalid asset value: %w", err)
	}
	symbol := parts[1]

	precision := uint8(3)
	switch symbol {
	case "VESTS":
		precision = 6
	}

	satoshis := int64(math.Round(val * math.Pow(10, float64(precision))))

	wireSymbol := symbol
	switch symbol {
	case "HIVE":
		wireSymbol = "STEEM"
	case "HBD":
		wireSymbol = "SBD"
	}

	if len(wireSymbol) > 7 {
		return fmt.Errorf("asset symbol exceeds 7 characters: %s", wireSymbol)
	}

	if err := binary.Write(buf, binary.LittleEndian, satoshis); err != nil {
		return err
	}

	buf.WriteByte(precision)

	symbolBytes := []byte(wireSymbol)
	buf.Write(symbolBytes)
	for i := len(symbolBytes); i < 7; i++ {
		buf.WriteByte(0)
	}

	return nil
}

type authority struct {
	WeightThreshold uint32              `json:"weight_threshold"`
	AccountAuths    [][]json.RawMessage `json:"account_auths"`
	KeyAuths        [][]json.RawMessage `json:"key_auths"`
}

func serializeAuthority(buf *bytes.Buffer, auth authority) error {
	if err := binary.Write(buf, binary.LittleEndian, auth.WeightThreshold); err != nil {
		return err
	}
	if err := serializeWeightedAuths(buf, auth.AccountAuths, false); err != nil {
		return err
	}
	return serializeWeightedAuths(buf, auth.KeyAuths, true)
}

func serializeWeightedAuths(buf *bytes.Buffer, auths [][]json.RawMessage, publicKeys bool) error {
	type weightedAuth struct {
		name   string
		weight uint16
	}
	parsed := make([]weightedAuth, 0, len(auths))
	for _, entry := range auths {
		if len(entry) != 2 {
			return errors.New("authority entry must contain a name and weight")
		}
		var item weightedAuth
		if err := json.Unmarshal(entry[0], &item.name); err != nil {
			return fmt.Errorf("invalid authority name: %w", err)
		}
		if err := json.Unmarshal(entry[1], &item.weight); err != nil {
			var weight string
			if stringErr := json.Unmarshal(entry[1], &weight); stringErr != nil {
				return fmt.Errorf("invalid authority weight: %w", err)
			}
			parsedWeight, parseErr := strconv.ParseUint(weight, 10, 16)
			if parseErr != nil {
				return fmt.Errorf("invalid authority weight %q: %w", weight, parseErr)
			}
			item.weight = uint16(parsedWeight)
		}
		parsed = append(parsed, item)
	}
	sort.Slice(parsed, func(i, j int) bool { return parsed[i].name < parsed[j].name })

	writeVarint(buf, uint64(len(parsed)))
	for _, entry := range parsed {
		if publicKeys {
			if err := serializePublicKey(buf, entry.name); err != nil {
				return err
			}
		} else {
			serializeString(buf, entry.name)
		}
		if err := binary.Write(buf, binary.LittleEndian, entry.weight); err != nil {
			return err
		}
	}
	return nil
}

func serializePublicKey(buf *bytes.Buffer, publicKey string) error {
	if strings.HasPrefix(publicKey, "STM") || strings.HasPrefix(publicKey, "TST") {
		publicKey = publicKey[3:]
	}
	decoded, err := base58Decode(publicKey)
	if err != nil {
		return err
	}
	if len(decoded) != 37 {
		return fmt.Errorf("invalid public key length: %d", len(decoded))
	}
	buf.Write(decoded[:33])
	return nil
}

func base58Decode(encoded string) ([]byte, error) {
	value := big.NewInt(0)
	base := big.NewInt(58)
	for _, char := range encoded {
		index := strings.IndexRune(base58Alphabet, char)
		if index < 0 {
			return nil, fmt.Errorf("invalid base58 character: %q", char)
		}
		value.Mul(value, base)
		value.Add(value, big.NewInt(int64(index)))
	}
	decoded := value.Bytes()
	for _, char := range encoded {
		if char != '1' {
			break
		}
		decoded = append([]byte{0}, decoded...)
	}
	return decoded, nil
}

func serializeOperation(opName string, bodyJSON json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer

	switch opName {
	case "vote":
		writeVarint(&buf, 0)
		var op struct {
			Voter    string `json:"voter"`
			Author   string `json:"author"`
			Permlink string `json:"permlink"`
			Weight   int16  `json:"weight"`
		}
		if err := json.Unmarshal(bodyJSON, &op); err != nil {
			return nil, err
		}
		serializeString(&buf, op.Voter)
		serializeString(&buf, op.Author)
		serializeString(&buf, op.Permlink)
		if err := binary.Write(&buf, binary.LittleEndian, op.Weight); err != nil {
			return nil, err
		}

	case "comment":
		writeVarint(&buf, 1)
		var op struct {
			ParentAuthor   string `json:"parent_author"`
			ParentPermlink string `json:"parent_permlink"`
			Author         string `json:"author"`
			Permlink       string `json:"permlink"`
			Title          string `json:"title"`
			Body           string `json:"body"`
			JSONMetadata   string `json:"json_metadata"`
		}
		if err := json.Unmarshal(bodyJSON, &op); err != nil {
			return nil, err
		}
		serializeString(&buf, op.ParentAuthor)
		serializeString(&buf, op.ParentPermlink)
		serializeString(&buf, op.Author)
		serializeString(&buf, op.Permlink)
		serializeString(&buf, op.Title)
		serializeString(&buf, op.Body)
		serializeString(&buf, op.JSONMetadata)

	case "transfer":
		writeVarint(&buf, 2)
		var op struct {
			From   string `json:"from"`
			To     string `json:"to"`
			Amount Asset  `json:"amount"`
			Memo   string `json:"memo"`
		}
		if err := json.Unmarshal(bodyJSON, &op); err != nil {
			return nil, err
		}
		serializeString(&buf, op.From)
		serializeString(&buf, op.To)
		if err := serializeAsset(&buf, op.Amount.String()); err != nil {
			return nil, err
		}
		serializeString(&buf, op.Memo)

	case "transfer_to_vesting":
		writeVarint(&buf, 3)
		var op struct {
			From   string `json:"from"`
			To     string `json:"to"`
			Amount Asset  `json:"amount"`
		}
		if err := json.Unmarshal(bodyJSON, &op); err != nil {
			return nil, err
		}
		serializeString(&buf, op.From)
		serializeString(&buf, op.To)
		if err := serializeAsset(&buf, op.Amount.String()); err != nil {
			return nil, err
		}

	case "withdraw_vesting":
		writeVarint(&buf, 4)
		var op struct {
			Account       string `json:"account"`
			VestingShares Asset  `json:"vesting_shares"`
		}
		if err := json.Unmarshal(bodyJSON, &op); err != nil {
			return nil, err
		}
		serializeString(&buf, op.Account)
		if err := serializeAsset(&buf, op.VestingShares.String()); err != nil {
			return nil, err
		}

	case "account_create":
		writeVarint(&buf, 9)
		var op struct {
			Fee            Asset     `json:"fee"`
			Creator        string    `json:"creator"`
			NewAccountName string    `json:"new_account_name"`
			Owner          authority `json:"owner"`
			Active         authority `json:"active"`
			Posting        authority `json:"posting"`
			MemoKey        string    `json:"memo_key"`
			JSONMetadata   string    `json:"json_metadata"`
		}
		if err := json.Unmarshal(bodyJSON, &op); err != nil {
			return nil, err
		}
		if err := serializeAsset(&buf, op.Fee.String()); err != nil {
			return nil, err
		}
		serializeString(&buf, op.Creator)
		serializeString(&buf, op.NewAccountName)
		if err := serializeAuthority(&buf, op.Owner); err != nil {
			return nil, err
		}
		if err := serializeAuthority(&buf, op.Active); err != nil {
			return nil, err
		}
		if err := serializeAuthority(&buf, op.Posting); err != nil {
			return nil, err
		}
		if err := serializePublicKey(&buf, op.MemoKey); err != nil {
			return nil, err
		}
		serializeString(&buf, op.JSONMetadata)

	case "transfer_to_savings":
		writeVarint(&buf, 32)
		var op struct {
			From   string `json:"from"`
			To     string `json:"to"`
			Amount Asset  `json:"amount"`
			Memo   string `json:"memo"`
		}
		if err := json.Unmarshal(bodyJSON, &op); err != nil {
			return nil, err
		}
		serializeString(&buf, op.From)
		serializeString(&buf, op.To)
		if err := serializeAsset(&buf, op.Amount.String()); err != nil {
			return nil, err
		}
		serializeString(&buf, op.Memo)

	case "transfer_from_savings":
		writeVarint(&buf, 33)
		var op struct {
			From      string `json:"from"`
			RequestID uint32 `json:"request_id"`
			To        string `json:"to"`
			Amount    Asset  `json:"amount"`
			Memo      string `json:"memo"`
		}
		if err := json.Unmarshal(bodyJSON, &op); err != nil {
			return nil, err
		}
		serializeString(&buf, op.From)
		if err := binary.Write(&buf, binary.LittleEndian, op.RequestID); err != nil {
			return nil, err
		}
		serializeString(&buf, op.To)
		if err := serializeAsset(&buf, op.Amount.String()); err != nil {
			return nil, err
		}
		serializeString(&buf, op.Memo)

	case "cancel_transfer_from_savings":
		writeVarint(&buf, 34)
		var op struct {
			From      string `json:"from"`
			RequestID uint32 `json:"request_id"`
		}
		if err := json.Unmarshal(bodyJSON, &op); err != nil {
			return nil, err
		}
		serializeString(&buf, op.From)
		if err := binary.Write(&buf, binary.LittleEndian, op.RequestID); err != nil {
			return nil, err
		}

	case "custom_json":
		writeVarint(&buf, 18)
		var op struct {
			RequiredAuths        []string `json:"required_auths"`
			RequiredPostingAuths []string `json:"required_posting_auths"`
			ID                   string   `json:"id"`
			JSON                 string   `json:"json"`
		}
		if err := json.Unmarshal(bodyJSON, &op); err != nil {
			return nil, err
		}
		writeVarint(&buf, uint64(len(op.RequiredAuths)))
		for _, auth := range op.RequiredAuths {
			serializeString(&buf, auth)
		}
		writeVarint(&buf, uint64(len(op.RequiredPostingAuths)))
		for _, auth := range op.RequiredPostingAuths {
			serializeString(&buf, auth)
		}
		serializeString(&buf, op.ID)
		serializeString(&buf, op.JSON)

	case "pow":
		writeVarint(&buf, 14)
		// Dummy serialization for deprecated PoW operation to allow testing/hex conversion
		buf.Write(make([]byte, 32))

	default:
		return nil, fmt.Errorf("operation '%s' is not supported by hoverfly signature validation", opName)
	}

	return buf.Bytes(), nil
}

func RecoverPublicKey(sigHex string, digest []byte) (string, error) {
	sigBytes, err := hex.DecodeString(sigHex)
	if err != nil {
		return "", err
	}
	if len(sigBytes) != 65 {
		return "", fmt.Errorf("invalid signature length: expected 65, got %d", len(sigBytes))
	}

	recByte := sigBytes[0]
	if recByte < 27 || recByte > 34 {
		return "", fmt.Errorf("invalid recovery byte: %d", recByte)
	}

	pub, _, err := ecdsa.RecoverCompact(sigBytes, digest)
	if err != nil {
		return "", err
	}

	pubBytes := pub.SerializeCompressed()

	hasher := ripemd160.New()
	hasher.Write(pubBytes)
	checksum := hasher.Sum(nil)[:4]

	payload := append(pubBytes, checksum...)
	return "STM" + Base58Encode(payload), nil
}

func VerifySignatures(tx *Transaction, chainID string) ([]string, error) {
	if len(tx.Signatures) == 0 {
		return nil, errors.New("transaction has no signatures")
	}

	txBytes, err := tx.Serialize()
	if err != nil {
		return nil, fmt.Errorf("failed to serialize transaction: %w", err)
	}

	chainBytes, err := hex.DecodeString(chainID)
	if err != nil {
		return nil, fmt.Errorf("invalid chain ID hex: %w", err)
	}

	hasher := sha256.New()
	hasher.Write(chainBytes)
	hasher.Write(txBytes)
	digest := hasher.Sum(nil)

	var recoveredKeys []string
	for _, sigHex := range tx.Signatures {
		pubKey, err := RecoverPublicKey(sigHex, digest)
		if err != nil {
			return nil, fmt.Errorf("failed to recover public key from signature: %w", err)
		}
		recoveredKeys = append(recoveredKeys, pubKey)
	}

	return recoveredKeys, nil
}
