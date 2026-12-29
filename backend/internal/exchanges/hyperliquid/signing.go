package hyperliquid

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync/atomic"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/vmihailenco/msgpack/v5"
)

// The actions sent. The venue hashes an action's fields in the order it lists
// them, which is the order they have here.

type orderAction struct {
	Type     string      `json:"type" msgpack:"type"`
	Orders   []orderSent `json:"orders" msgpack:"orders"`
	Grouping string      `json:"grouping" msgpack:"grouping"`
}

type orderSent struct {
	Asset      int       `json:"a" msgpack:"a"`
	Buy        bool      `json:"b" msgpack:"b"`
	Price      string    `json:"p" msgpack:"p"` // with no trailing zeros, as is the size
	Size       string    `json:"s" msgpack:"s"`
	ReduceOnly bool      `json:"r" msgpack:"r"`
	Kind       orderKind `json:"t" msgpack:"t"`
	ClientID   string    `json:"c" msgpack:"c"`
}

type orderKind struct {
	Limit struct {
		TimeInForce string `json:"tif" msgpack:"tif"`
	} `json:"limit" msgpack:"limit"`
}

type leverageAction struct {
	Type     string `json:"type" msgpack:"type"`
	Asset    int    `json:"asset" msgpack:"asset"`
	IsCross  bool   `json:"isCross" msgpack:"isCross"`
	Leverage int    `json:"leverage" msgpack:"leverage"`
}

type marginAction struct {
	Type  string `json:"type" msgpack:"type"`
	Asset int    `json:"asset" msgpack:"asset"`
	IsBuy bool   `json:"isBuy" msgpack:"isBuy"`
	Units int    `json:"ntli" msgpack:"ntli"` // of usdcUnits
}

// act signs an action with the API wallet and sends it to the venue's exchange
// endpoint, and decodes the reply into out if it is not nil.
//
// CCXT (4.5.92) only carries the request: no instance of it is given the key.
// One that holds an account's address and key sends two actions of CCXT's own on
// the account's behalf, as soon as its markets are loaded or it is asked for an
// order: a referral code, and the approval of a builder fee. Every order it makes
// then names CCXT as its builder. And it signs a margin change with one field's
// name wrong ("Ntli"), which the venue takes for another wallet's.
func (c *Client) act(action, out any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%T panic: %v", action, r)
		}
	}()
	if !c.HasCredentials() {
		return errNoCredential
	}
	nonce := nextNonce()
	signed, err := sign(action, nonce, c.agentKey)
	if err != nil {
		return err
	}
	// CCXT writes a request out of maps.
	raw, err := json.Marshal(action)
	if err != nil {
		return err
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	reply := <-c.api.PrivatePostExchange(map[string]any{"action": fields, "nonce": nonce, "signature": signed})
	if reply.Err != nil {
		return reply.Err
	}
	if raw, err = json.Marshal(reply.Raw); err != nil {
		return err
	}
	var status struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &status); err != nil || status.Status != "ok" {
		return fmt.Errorf("%w: it does not say ok", errUnreadable)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%w: %w", errUnreadable, err)
	}
	return nil
}

// The two parts of the EIP-712 message that are the same for every action: the
// domain (Exchange, version 1, chain 1337, no contract) and the type.
var (
	signingDomain = crypto.Keccak256(
		crypto.Keccak256([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)")),
		crypto.Keccak256([]byte("Exchange")), crypto.Keccak256([]byte("1")),
		common.BigToHash(big.NewInt(1337)).Bytes(), make([]byte, common.HashLength))
	agentType = crypto.Keccak256([]byte("Agent(string source,bytes32 connectionId)"))
	mainnet   = crypto.Keccak256([]byte("a"))
)

// sign is the venue's signature of an action (its "L1 action" scheme): the action
// in msgpack, the nonce and a zero byte for "not for a vault" are hashed, and the
// hash is signed as the connection of an "Agent".
func sign(action any, nonce int64, key string) (map[string]any, error) {
	packed, err := msgpack.Marshal(action)
	if err != nil {
		return nil, fmt.Errorf("encode action: %w", err)
	}
	private, err := crypto.HexToECDSA(strings.TrimPrefix(key, "0x"))
	if err != nil {
		return nil, errNoCredential // the error can quote the key
	}
	connection := crypto.Keccak256(append(binary.BigEndian.AppendUint64(packed, uint64(nonce)), 0))
	digest := crypto.Keccak256([]byte{0x19, 0x01}, signingDomain, crypto.Keccak256(agentType, mainnet, connection))
	signature, err := crypto.Sign(digest, private)
	if err != nil {
		return nil, fmt.Errorf("sign action: %w", err)
	}
	return map[string]any{
		"r": hexutil.Encode(signature[:32]), "s": hexutil.Encode(signature[32:64]), "v": int(signature[64]) + 27,
	}, nil
}

// errNoCredential is a private call on a client with no usable credential.
var errNoCredential = errors.New("no usable credential")

// refusal is what the venue said when it refused an action, or "" for an error
// that is not a refusal: no reply, or one that is not the venue's. CCXT gives a
// text it does not know the type it gives an unreadable reply, so the reply,
// which its error quotes, is read here.
func refusal(err error) string {
	var ccxtErr *ccxt.Error
	if !errors.As(err, &ccxtErr) {
		return ""
	}
	start := strings.IndexByte(ccxtErr.Message, '{')
	if start < 0 {
		return ""
	}
	var reply struct {
		Status   string          `json:"status"`
		Response json.RawMessage `json:"response"`
	}
	if json.NewDecoder(strings.NewReader(ccxtErr.Message[start:])).Decode(&reply) != nil {
		return ""
	}
	switch reply.Status {
	case "err":
		var text string
		if json.Unmarshal(reply.Response, &text) != nil {
			return ""
		}
		return text
	case "ok":
		var response struct {
			Data struct {
				Statuses []orderOutcome `json:"statuses"`
			} `json:"data"`
		}
		if json.Unmarshal(reply.Response, &response) != nil || len(response.Data.Statuses) != 1 {
			return ""
		}
		return response.Data.Statuses[0].Error
	}
	return ""
}

// lastNonce is the last nonce given out in this process.
var lastNonce atomic.Int64

// nextNonce is the time in milliseconds, and later than any returned before. The
// venue refuses a nonce that the API wallet has used, and with the time alone two
// actions of one millisecond would share one.
func nextNonce() int64 {
	for {
		last := lastNonce.Load()
		next := max(time.Now().UnixMilli(), last+1)
		if lastNonce.CompareAndSwap(last, next) {
			return next
		}
	}
}
