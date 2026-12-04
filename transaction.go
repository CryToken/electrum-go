package electrum

import (
	"encoding/json"
	"fmt"
	"math/big"
)

type ScriptPubKey struct {
	Addresses []string `json:"addresses,omitempty"`
	Address   string   `json:"address,omitempty"`
	Desc      string   `json:"desc,omitempty"`
	Asm       string   `json:"asm"`
	Hex       string   `json:"hex"`
	ReqSigs   int      `json:"reqSigs,omitempty"`
	Type      string   `json:"type"`
}

type ScriptSig struct {
	Asm string `json:"asm"`
	Hex string `json:"hex"`
}

type Vin struct {
	Txid        string    `json:"txid"`
	Vout        int       `json:"vout"`
	ScriptSig   ScriptSig `json:"scriptSig"`
	Sequence    uint32    `json:"sequence"`
	Txinwitness []string  `json:"txinwitness"`
}

type Vout struct {
	// Value is the server amount in whole coins, retained for compatibility.
	Value float64 `json:"value"`
	// ValueUnits is the exact amount in satoshis or litoshis.
	ValueUnits   int64        `json:"-"`
	N            int          `json:"n"`
	ScriptPubKey ScriptPubKey `json:"scriptPubKey"`
}

func (v *Vout) UnmarshalJSON(data []byte) error {
	type output Vout
	var decoded struct {
		output
		Amount json.Number `json:"value"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.Amount == "" {
		return fmt.Errorf("transaction output is missing its value")
	}
	value, err := decoded.Amount.Float64()
	if err != nil {
		return err
	}
	amount, ok := new(big.Rat).SetString(string(decoded.Amount))
	if !ok {
		return fmt.Errorf("invalid transaction output value %q", decoded.Amount)
	}
	amount.Mul(amount, big.NewRat(100_000_000, 1))
	if !amount.IsInt() || !amount.Num().IsInt64() || amount.Sign() < 0 {
		return fmt.Errorf("invalid transaction output value %q", decoded.Amount)
	}
	*v = Vout(decoded.output)
	v.Value = value
	v.ValueUnits = amount.Num().Int64()
	return nil
}

type Tx struct {
	BlockHash     string `json:"blockhash,omitempty"`
	BlockTime     int    `json:"blocktime,omitempty"`
	Confirmations int    `json:"confirmations,omitempty"`
	Hash          string `json:"hash"`
	Hex           string `json:"hex,omitempty"`
	Locktime      int    `json:"locktime"`
	Size          int    `json:"size"`
	Time          int    `json:"time,omitempty"`
	Txid          string `json:"txid"`
	Version       int    `json:"version"`
	Vin           []Vin  `json:"vin"`
	Vout          []Vout `json:"vout"`
	Vsize         int    `json:"vsize,omitempty"`
	Weight        int    `json:"weight,omitempty"`
}
