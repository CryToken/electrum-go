package electrum

import (
	"context"
	"errors"
	"fmt"
)

type Balance struct {
	Confirmed   int64 `json:"confirmed"`
	Unconfirmed int64 `json:"unconfirmed"`
}

type TxHistory struct {
	TxHash string `json:"tx_hash"`
	Height int    `json:"height"`
	Fee    *int64 `json:"fee,omitempty"`
}

type UTXO struct {
	TxHash   string `json:"tx_hash"`
	Position uint32 `json:"tx_pos"`
	Height   int    `json:"height"`
	Value    int64  `json:"value"`
}

// Ping waits for a response from the server.
func (c *Client) Ping(ctx context.Context) error {
	return c.Call(ctx, "server.ping", nil, nil)
}

func (c *Client) Balance(ctx context.Context, address string) (Balance, error) {
	hash, err := c.ScriptHashForAddress(address)
	if err != nil {
		return Balance{}, err
	}
	return c.BalanceByScriptHash(ctx, hash)
}

func (c *Client) BalanceByScriptHash(ctx context.Context, hash ScriptHash) (Balance, error) {
	var balance Balance
	err := c.Call(ctx, "blockchain.scripthash.get_balance", [1]ScriptHash{hash}, &balance)
	return balance, err
}

func (c *Client) History(ctx context.Context, address string) ([]TxHistory, error) {
	hash, err := c.ScriptHashForAddress(address)
	if err != nil {
		return nil, err
	}
	return c.HistoryByScriptHash(ctx, hash)
}

func (c *Client) HistoryByScriptHash(ctx context.Context, hash ScriptHash) ([]TxHistory, error) {
	var history []TxHistory
	err := c.Call(ctx, "blockchain.scripthash.get_history", [1]ScriptHash{hash}, &history)
	return history, err
}

func (c *Client) ListUnspent(ctx context.Context, address string) ([]UTXO, error) {
	hash, err := c.ScriptHashForAddress(address)
	if err != nil {
		return nil, err
	}
	return c.ListUnspentByScriptHash(ctx, hash)
}

func (c *Client) ListUnspentByScriptHash(ctx context.Context, hash ScriptHash) ([]UTXO, error) {
	var utxos []UTXO
	err := c.Call(ctx, "blockchain.scripthash.listunspent", [1]ScriptHash{hash}, &utxos)
	return utxos, err
}

// RawTransaction returns the server's hex-encoded transaction.
func (c *Client) RawTransaction(ctx context.Context, txid string) (string, error) {
	var raw string
	err := c.Call(ctx, "blockchain.transaction.get", [1]string{txid}, &raw)
	return raw, err
}

// VerboseTransaction decodes the server-specific verbose representation.
// For portable transaction data use RawTransaction.
func (c *Client) VerboseTransaction(ctx context.Context, txid string) (*Tx, error) {
	var tx *Tx
	err := c.Call(ctx, "blockchain.transaction.get", [2]any{txid, true}, &tx)
	if err != nil {
		return nil, err
	}
	if tx == nil {
		return nil, fmt.Errorf("%w: null verbose transaction", ErrProtocol)
	}
	return tx, nil
}

func (c *Client) BlockHeader(ctx context.Context, height uint32) (string, error) {
	var header string
	err := c.Call(ctx, "blockchain.block.header", [1]uint32{height}, &header)
	return header, err
}

// BlockHeaders returns the headers as separate hex strings, regardless of protocol version.
func (c *Client) BlockHeaders(ctx context.Context, start, count uint32) ([]string, error) {
	var response struct {
		Count   uint32   `json:"count"`
		Hex     *string  `json:"hex"`
		Headers []string `json:"headers"`
	}
	if err := c.Call(ctx, "blockchain.block.headers", [2]uint32{start, count}, &response); err != nil {
		return nil, err
	}
	if response.Count > count {
		return nil, fmt.Errorf("%w: server returned more headers than requested", ErrProtocol)
	}
	const headerLen = 160 // Bitcoin and Litecoin headers are 80 bytes on the wire.
	if response.Hex == nil {
		if uint64(len(response.Headers)) != uint64(response.Count) {
			return nil, fmt.Errorf("%w: incorrect number of headers", ErrProtocol)
		}
		for _, header := range response.Headers {
			if len(header) != headerLen {
				return nil, fmt.Errorf("%w: incorrect header length", ErrProtocol)
			}
		}
		return response.Headers, nil
	}
	data := *response.Hex
	if uint64(len(data)) != uint64(response.Count)*headerLen {
		return nil, fmt.Errorf("%w: incorrect concatenated header length", ErrProtocol)
	}
	headers := make([]string, response.Count)
	for i := range headers {
		headers[i] = data[i*headerLen : (i+1)*headerLen]
	}
	return headers, nil
}

// Broadcast sends an already signed raw transaction. If transmission started but
// no answer was received, the error wraps ErrBroadcastUnknown. Check the transaction
// by its txid before deciding whether to submit it again.
func (c *Client) Broadcast(ctx context.Context, raw string) (string, error) {
	session, err := c.current()
	if err != nil {
		return "", err
	}
	ctx, cancel := c.requestContext(ctx)
	defer cancel()
	const method = "blockchain.transaction.broadcast"
	var outcomes [1]rpcOutcome
	if err := session.run(ctx, []rpcRequest{{method: method, params: [1]string{raw}}}, outcomes[:], false); err != nil {
		return "", err
	}
	var txid string
	outcome := outcomes[0]
	err = decodeResult(method, outcome, &txid)
	var rejected *RPCError
	if err == nil && txid != "" {
		return txid, nil
	}
	if errors.As(err, &rejected) || !outcome.started {
		return "", err
	}
	if err == nil {
		err = fmt.Errorf("%w: empty broadcast result", ErrProtocol)
	}
	return "", fmt.Errorf("%w: %w", ErrBroadcastUnknown, err)
}
