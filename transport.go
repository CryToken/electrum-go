package electrum

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrClosed           = errors.New("electrum: client closed")
	ErrDisconnected     = errors.New("electrum: connection lost")
	ErrReconnecting     = errors.New("electrum: reconnecting")
	ErrProtocol         = errors.New("electrum: invalid protocol message")
	ErrFrameTooLarge    = errors.New("electrum: message exceeds size limit")
	ErrBatchTooLarge    = errors.New("electrum: too many requests in batch")
	ErrBroadcastUnknown = errors.New("electrum: broadcast outcome unknown")
)

// RPCError reports an error returned by the Electrum server.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("electrum RPC %d: %s", e.Code, e.Message)
}

type rpcRequest struct {
	method string
	params any
	// onResult runs in wire order, before the next notification is read.
	onResult func(json.RawMessage) error
}

type wireRequest struct {
	Version string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type wireMessage struct {
	ID     uint64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rpcOutcome struct {
	index   int
	result  json.RawMessage
	err     error
	started bool
}

type pendingCall struct {
	ready    chan<- rpcOutcome
	index    int
	onResult func(json.RawMessage) error
}

type writeFrame struct {
	ctx     context.Context
	data    []byte
	started atomic.Bool
}

type transport struct {
	conn    net.Conn
	cfg     Config
	notify  func(*transport, string, json.RawMessage) error
	writes  chan *writeFrame
	done    chan struct{}
	wg      sync.WaitGroup
	nextID  atomic.Uint64
	info    ServerInfo
	version protocolVersion

	mu      sync.Mutex
	pending map[uint64]pendingCall
	space   chan struct{} // allocated only while callers are waiting for capacity
	err     error         // stored before done is closed
}

func newTransport(conn net.Conn, cfg Config, notify func(*transport, string, json.RawMessage) error) *transport {
	t := &transport{
		conn: conn, cfg: cfg, notify: notify,
		writes: make(chan *writeFrame, cfg.MaxInFlight), done: make(chan struct{}),
		pending: make(map[uint64]pendingCall),
	}
	t.wg.Add(2)
	go t.readLoop()
	go t.writeLoop()
	return t
}

func (t *transport) fail(err error) {
	t.mu.Lock()
	if t.err != nil {
		t.mu.Unlock()
		return
	}
	t.err = err
	clear(t.pending)
	close(t.done)
	t.mu.Unlock()
	if encrypted, ok := t.conn.(*tls.Conn); ok {
		// Abort outstanding I/O without blocking on the TLS close-notify handshake.
		_ = encrypted.NetConn().Close()
	} else {
		_ = t.conn.Close()
	}
}

func (t *transport) connectionError() error {
	select {
	case <-t.done:
		return t.err
	default:
		return nil
	}
}

func (t *transport) signalSpace() {
	if t.space != nil {
		close(t.space)
		t.space = nil
	}
}

func (t *transport) reserve(ctx context.Context, first uint64, requests []rpcRequest, ready chan<- rpcOutcome) error {
	for {
		t.mu.Lock()
		err := t.err
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			t.mu.Unlock()
			return err
		}
		if len(t.pending)+len(requests) <= t.cfg.MaxInFlight {
			for i, request := range requests {
				t.pending[first+uint64(i)] = pendingCall{ready, i, request.onResult}
			}
			t.mu.Unlock()
			return nil
		}
		if t.space == nil {
			t.space = make(chan struct{})
		}
		space := t.space
		t.mu.Unlock()
		select {
		case <-space:
		case <-t.done:
			return t.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

var singleReplies = sync.Pool{New: func() any { return make(chan rpcOutcome, 1) }}

// run sends either independent newline-delimited requests or one JSON-RPC batch.
func (t *transport) run(ctx context.Context, requests []rpcRequest, outcomes []rpcOutcome, batch bool) error {
	if len(requests) == 0 {
		return nil
	}
	if len(requests) > t.cfg.MaxInFlight {
		return ErrBatchTooLarge
	}
	first := t.nextID.Add(uint64(len(requests))) - uint64(len(requests)) + 1
	var ready chan rpcOutcome
	if len(requests) == 1 {
		ready = singleReplies.Get().(chan rpcOutcome)
		defer func() {
			// Every path has removed this ID before recycling the channel.
			select {
			case <-ready:
			default:
			}
			singleReplies.Put(ready)
		}()
	} else {
		ready = make(chan rpcOutcome, len(requests))
	}
	if err := t.reserve(ctx, first, requests, ready); err != nil {
		return err
	}
	data, err := encodeRequests(first, requests, batch, t.cfg.MaxFrameBytes)
	if err != nil {
		t.mu.Lock()
		t.removePending(first, len(requests))
		t.mu.Unlock()
		return err
	}

	frame := &writeFrame{ctx: ctx, data: data}
	select {
	case t.writes <- frame:
	case <-ctx.Done():
	case <-t.done:
	}
	for received := 0; received < len(requests); received++ {
		select {
		case response := <-ready:
			outcomes[response.index] = response
		case <-ctx.Done():
			t.abort(first, outcomes, ready, frame, ctx.Err())
			return nil
		case <-t.done:
			t.abort(first, outcomes, ready, frame, t.err)
			return nil
		}
	}
	return nil
}

func (t *transport) abort(first uint64, outcomes []rpcOutcome, ready <-chan rpcOutcome, frame *writeFrame, err error) {
	t.mu.Lock()
	t.removePending(first, len(outcomes))
	started := frame.started.Load()
	for i := range outcomes {
		if outcomes[i].result == nil && outcomes[i].err == nil {
			outcomes[i] = rpcOutcome{index: i, err: err, started: started}
		}
	}
	// dispatch also holds mu, so no additional completed responses can arrive.
	for len(ready) > 0 {
		response := <-ready
		outcomes[response.index] = response
	}
	t.mu.Unlock()
}

func (t *transport) removePending(first uint64, count int) {
	for i := 0; i < count; i++ {
		delete(t.pending, first+uint64(i))
	}
	t.signalSpace()
}

func encodeRequests(first uint64, requests []rpcRequest, batch bool, limit int) ([]byte, error) {
	if !batch && len(requests) == 1 {
		request := requests[0]
		data, err := encodeRequest(first, request)
		if err != nil {
			return nil, err
		}
		if len(data) >= limit {
			return nil, ErrFrameTooLarge
		}
		return append(data, '\n'), nil
	}
	var data []byte
	if batch {
		data = append(data, '[')
	}
	for i, request := range requests {
		item, err := encodeRequest(first+uint64(i), request)
		if err != nil {
			return nil, err
		}
		if batch && i != 0 {
			data = append(data, ',')
		}
		if len(item) >= limit || (batch && len(data)+len(item)+2 > limit) {
			return nil, ErrFrameTooLarge
		}
		data = append(data, item...)
		if !batch {
			data = append(data, '\n')
		}
	}
	if batch {
		data = append(data, ']', '\n')
	}
	return data, nil
}

func encodeRequest(id uint64, request rpcRequest) ([]byte, error) {
	switch request.method {
	case "blockchain.scripthash.get_balance", "blockchain.scripthash.get_history",
		"blockchain.scripthash.listunspent", subscribeMethod, unsubscribeMethod:
		if params, ok := request.params.([1]ScriptHash); ok {
			hash := string(params[0])
			var decoded [32]byte
			if len(hash) == hex.EncodedLen(len(decoded)) {
				if _, err := hex.Decode(decoded[:], []byte(hash)); err == nil {
					return encodeScriptHashRequest(id, request.method, hash), nil
				}
			}
		}
	}
	params := request.params
	if params == nil {
		// Some servers require params even for methods with no arguments.
		params = [0]any{}
	}
	data, err := json.Marshal(wireRequest{"2.0", id, request.method, params})
	if err != nil {
		return nil, fmt.Errorf("electrum: encode %s: %w", request.method, err)
	}
	return data, nil
}

// The method is a fixed RPC name and the script hash is verified hex.
func encodeScriptHashRequest(id uint64, method, hash string) []byte {
	data := make([]byte, 0, len(method)+len(hash)+64)
	data = append(data, "{\"jsonrpc\":\"2.0\",\"id\":"...)
	data = strconv.AppendUint(data, id, 10)
	data = append(data, ",\"method\":\""...)
	data = append(data, method...)
	data = append(data, "\",\"params\":[\""...)
	data = append(data, hash...)
	return append(data, "\"]}"...)
}

func (t *transport) writeLoop() {
	defer t.wg.Done()
	writer := bufio.NewWriterSize(t.conn, 32*1024)
	for {
		var frame *writeFrame
		select {
		case <-t.done:
			return
		case frame = <-t.writes:
		}
		if err := t.conn.SetWriteDeadline(time.Now().Add(t.cfg.WriteTimeout)); err != nil {
			t.fail(fmt.Errorf("%w: %w", ErrDisconnected, err))
			return
		}
		for i := 0; ; i++ {
			if frame.ctx.Err() == nil {
				frame.started.Store(true)
				if frame.ctx.Err() == nil && t.connectionError() == nil {
					if _, err := writer.Write(frame.data); err != nil {
						t.fail(fmt.Errorf("%w: write: %w", ErrDisconnected, err))
						return
					}
				}
			}
			if i == 15 || writer.Available() == 0 || len(t.writes) == 0 {
				break
			}
			frame = <-t.writes // only this goroutine consumes writes
		}
		if err := writer.Flush(); err != nil {
			t.fail(fmt.Errorf("%w: write: %w", ErrDisconnected, err))
			return
		}
	}
}

func (t *transport) readLoop() {
	defer t.wg.Done()
	reader := bufio.NewReaderSize(t.conn, 32*1024)
	var scratch []byte
	for {
		line, err := readFrame(reader, &scratch, t.cfg.MaxFrameBytes)
		if err == nil {
			err = t.dispatchFrame(line)
		}
		if err != nil {
			t.fail(err)
			return
		}
		if cap(scratch) > 256*1024 {
			scratch = nil
		}
	}
}

func readFrame(reader *bufio.Reader, scratch *[]byte, limit int) ([]byte, error) {
	data := (*scratch)[:0]
	for {
		part, err := reader.ReadSlice('\n')
		if len(part) > limit-len(data) {
			return nil, ErrFrameTooLarge
		}
		switch err {
		case nil:
			if len(data) == 0 {
				return part, nil
			}
			data = append(data, part...)
			*scratch = data
			return data, nil
		case bufio.ErrBufferFull:
			data = append(data, part...)
		default:
			return nil, fmt.Errorf("%w: read: %w", ErrDisconnected, err)
		}
	}
}

func (t *transport) dispatchFrame(line []byte) error {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return fmt.Errorf("%w: empty frame", ErrProtocol)
	}
	if line[0] != '[' {
		var message wireMessage
		if err := json.Unmarshal(line, &message); err != nil {
			return fmt.Errorf("%w: %w", ErrProtocol, err)
		}
		return t.dispatch(message)
	}
	// Decode incrementally to avoid a second full-size allocation for large batches.
	decoder := json.NewDecoder(bytes.NewReader(line))
	_, _ = decoder.Token()
	if !decoder.More() {
		return fmt.Errorf("%w: empty batch", ErrProtocol)
	}
	for decoder.More() {
		var message wireMessage
		if err := decoder.Decode(&message); err != nil {
			return fmt.Errorf("%w: %w", ErrProtocol, err)
		}
		if err := t.dispatch(message); err != nil {
			return err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return fmt.Errorf("%w: %w", ErrProtocol, err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("%w: data after batch", ErrProtocol)
	}
	return nil
}

func (t *transport) dispatch(message wireMessage) error {
	if message.ID == 0 {
		if message.Method != "" {
			return t.notify(t, message.Method, message.Params)
		}
		return fmt.Errorf("%w: message without request ID or notification method", ErrProtocol)
	}
	if message.Method != "" || (message.Error == nil) == (message.Result == nil) {
		return fmt.Errorf("%w: invalid response for ID %d", ErrProtocol, message.ID)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	call, ok := t.pending[message.ID]
	if !ok {
		return nil // a reply to a canceled request
	}
	delete(t.pending, message.ID)
	t.signalSpace()
	outcome := rpcOutcome{index: call.index, result: message.Result, started: true}
	if message.Error != nil {
		outcome.err = message.Error
	} else if call.onResult != nil {
		outcome.err = call.onResult(message.Result)
	}
	call.ready <- outcome
	return nil
}
