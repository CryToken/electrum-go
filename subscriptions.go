package electrum

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

const (
	subscribeMethod   = "blockchain.scripthash.subscribe"
	unsubscribeMethod = "blockchain.scripthash.unsubscribe"
	subscriptionChunk = 64
)

var (
	ErrTooManySubscriptions = errors.New("electrum: address subscription limit reached")
	ErrSlowSubscriber       = errors.New("electrum: address update queue is full")
)

// ScriptStatus distinguishes a server's null status from a non-null status hash.
type ScriptStatus struct {
	Hash       string
	HasHistory bool
}

// AddressSubscription reports an address's initial state or its individual subscription error.
type AddressSubscription struct {
	Address    string
	ScriptHash ScriptHash
	Status     ScriptStatus
	Err        error
}

// AddressUpdate reports a change for one subscribed address.
// Resynced marks the current state after reconnection, including unchanged status hashes.
type AddressUpdate struct {
	Address    string
	ScriptHash ScriptHash
	Status     ScriptStatus
	Resynced   bool
}

// Updates returns the shared stream for all address subscriptions on this client.
// Consume it continuously while subscribed. The stream closes on overflow or terminal disconnect.
// After it closes, call UpdatesErr for the cause.
func (c *Client) Updates() <-chan AddressUpdate {
	return c.subscriptions.updates
}

// UpdatesErr returns the terminal error of Updates, if any.
func (c *Client) UpdatesErr() error {
	c.subscriptions.mu.Lock()
	defer c.subscriptions.mu.Unlock()
	return c.subscriptions.err
}

func (c *Client) acquireSubscriptions(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return ErrClosed
	case c.subscriptionOp <- struct{}{}:
		// If both cases were ready, prefer canceling before changing registrations.
		err := ctx.Err()
		if c.ctx.Err() != nil {
			err = ErrClosed
		}
		if err != nil {
			<-c.subscriptionOp
		}
		return err
	}
}

// SubscribeAddresses adds addresses to Updates and returns the initial status for each input.
// An RPC or address error is recorded in its corresponding result. A top-level error prevents
// the operation from starting. Subscribing an already registered address returns its current
// status. Different addresses that resolve to the same script share one server subscription.
func (c *Client) SubscribeAddresses(ctx context.Context, addresses ...string) ([]AddressSubscription, error) {
	if len(addresses) == 0 {
		return nil, nil
	}
	ctx, cancel := c.requestContext(ctx)
	defer cancel()
	if err := c.acquireSubscriptions(ctx); err != nil {
		return nil, err
	}
	defer func() { <-c.subscriptionOp }()
	session, err := c.current()
	if err != nil {
		return nil, err
	}

	results := make([]AddressSubscription, len(addresses))
	var watches []*scriptWatch
	groups := make(map[*scriptWatch][]int)
	for i, address := range addresses {
		result := AddressSubscription{Address: address}
		if err := ctx.Err(); err != nil {
			result.Err = err
		} else {
			result.ScriptHash, result.Err = c.ScriptHashForAddress(address)
		}
		if result.Err == nil {
			watch, status, active, err := c.subscriptions.add(address, result.ScriptHash, session)
			result.Status, result.Err = status, err
			if err == nil && !active {
				if len(groups[watch]) == 0 {
					watches = append(watches, watch)
				}
				groups[watch] = append(groups[watch], i)
			}
		}
		results[i] = result
	}
	if len(watches) == 0 {
		return results, nil
	}
	subscriptions := c.subscribeWatches(ctx, session, watches)
	var failed []string
	for i, watch := range watches {
		for _, j := range groups[watch] {
			results[j].Status = subscriptions[i].status
			results[j].Err = subscriptions[i].err
			if subscriptions[i].err != nil {
				failed = append(failed, results[j].Address)
			}
		}
	}
	c.subscriptions.remove(failed)
	return results, nil
}

// UnsubscribeAddresses removes addresses from Updates and then requests server cleanup.
// Once local removal is committed, no further receive can yield an event for the removed
// address unless it is subscribed again. Server cleanup failures do not roll back removal.
// On protocol 1.4 and 1.4.1 removal is local because those servers have no unsubscribe RPC.
func (c *Client) UnsubscribeAddresses(ctx context.Context, addresses ...string) error {
	if len(addresses) == 0 {
		return nil
	}
	ctx, cancel := c.requestContext(ctx)
	defer cancel()
	if err := c.acquireSubscriptions(ctx); err != nil {
		return err
	}
	defer func() { <-c.subscriptionOp }()
	removed := c.subscriptions.remove(addresses)
	if len(removed) == 0 {
		return nil
	}
	session, err := c.current()
	if err != nil || session.version.less(unsubscribeProtocol) {
		return nil
	}
	requests := make([]rpcRequest, 0, len(removed))
	var hashes []ScriptHash
	for _, watch := range removed {
		if watch.session == session {
			requests = append(requests, rpcRequest{method: unsubscribeMethod, params: [1]ScriptHash{watch.hash}})
			hashes = append(hashes, watch.hash)
		}
	}
	var failures []error
	for i, outcome := range session.pipeline(ctx, requests) {
		var wasSubscribed bool
		if err := decodeResult(unsubscribeMethod, outcome, &wasSubscribed); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", hashes[i], err))
		}
	}
	return errors.Join(failures...)
}

type watchResult struct {
	status ScriptStatus
	err    error
}

func (c *Client) subscribeWatches(ctx context.Context, session *transport, watches []*scriptWatch) []watchResult {
	results := make([]watchResult, len(watches))
	requests := make([]rpcRequest, len(watches))
	for i, watch := range watches {
		requests[i] = rpcRequest{
			method: subscribeMethod,
			params: [1]ScriptHash{watch.hash},
			onResult: func(data json.RawMessage) error {
				status, err := parseStatus(data)
				if err != nil {
					return fmt.Errorf("%w: %w", ErrProtocol, err)
				}
				results[i].status = status
				return c.subscriptions.activate(session, watch, status)
			},
		}
	}
	for i, outcome := range session.pipeline(ctx, requests) {
		results[i].err = outcome.err
	}
	return results
}

func (t *transport) pipeline(ctx context.Context, requests []rpcRequest) []rpcOutcome {
	outcomes := make([]rpcOutcome, len(requests))
	chunk := min(subscriptionChunk, t.cfg.MaxInFlight)
	for start := 0; start < len(requests); start += chunk {
		end := min(start+chunk, len(requests))
		if err := t.run(ctx, requests[start:end], outcomes[start:end], false); err != nil {
			for i := start; i < end; i++ {
				outcomes[i].err = err
			}
		}
	}
	return outcomes
}

func (c *Client) restoreSession(session *transport) error {
	ctx, cancel := c.requestContext(c.ctx)
	defer cancel()
	if err := c.acquireSubscriptions(ctx); err != nil {
		return err
	}
	defer func() { <-c.subscriptionOp }()
	watches := c.subscriptions.snapshot()
	for _, result := range c.subscribeWatches(ctx, session, watches) {
		if result.err != nil {
			return result.err
		}
	}
	if err := session.connectionError(); err != nil {
		return err
	}
	c.mu.Lock()
	c.session = session
	c.mu.Unlock()
	c.subscriptions.resume(session, true)
	return nil
}

func parseStatus(data json.RawMessage) (ScriptStatus, error) {
	var hash *string
	if err := json.Unmarshal(data, &hash); err != nil {
		return ScriptStatus{}, err
	}
	if hash == nil {
		return ScriptStatus{}, nil
	}
	return ScriptStatus{Hash: *hash, HasHistory: true}, nil
}

type scriptWatch struct {
	hash    ScriptHash
	members map[string]*addressWatch
	session *transport
	status  ScriptStatus
}

type addressWatch struct {
	address string
	script  *scriptWatch
	removed chan struct{}
}

type queuedUpdate struct {
	watch    *addressWatch
	status   ScriptStatus
	resynced bool
}

type subscriptionHub struct {
	mu sync.Mutex

	byAddress    map[string]*addressWatch
	byHash       map[ScriptHash]*scriptWatch
	session      *transport
	maxAddresses int
	maxPending   int

	// These slots form a bounded ring. Only the dispatcher sends on updates.
	queue   []queuedUpdate
	head    int
	size    int
	sending *addressWatch
	sent    chan struct{} // created by remove only when it has to wait on sending

	updates chan AddressUpdate // unbuffered so removal can invalidate every queued event
	wake    chan struct{}
	halt    chan struct{}
	done    chan struct{}
	err     error
}

func newSubscriptionHub(maxAddresses, maxPending int) *subscriptionHub {
	return &subscriptionHub{
		byAddress: make(map[string]*addressWatch), byHash: make(map[ScriptHash]*scriptWatch),
		maxAddresses: maxAddresses, maxPending: maxPending,
		updates: make(chan AddressUpdate), wake: make(chan struct{}, 1),
		halt: make(chan struct{}), done: make(chan struct{}),
	}
}

func (h *subscriptionHub) add(address string, hash ScriptHash, session *transport) (*scriptWatch, ScriptStatus, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return nil, ScriptStatus{}, false, h.err
	}
	if existing := h.byAddress[address]; existing != nil {
		watch := existing.script
		return watch, watch.status, watch.session == session, nil
	}
	if len(h.byAddress) >= h.maxAddresses {
		return nil, ScriptStatus{}, false, ErrTooManySubscriptions
	}
	watch := h.byHash[hash]
	if watch == nil {
		watch = &scriptWatch{hash: hash, members: make(map[string]*addressWatch)}
		h.byHash[hash] = watch
	}
	member := &addressWatch{address: address, script: watch, removed: make(chan struct{})}
	h.byAddress[address] = member
	watch.members[address] = member
	return watch, watch.status, watch.session == session, nil
}

func (h *subscriptionHub) remove(addresses []string) []*scriptWatch {
	if len(addresses) == 0 {
		return nil
	}
	h.mu.Lock()
	var removed []*scriptWatch
	var sent <-chan struct{}
	changed := false
	for _, address := range addresses {
		member := h.byAddress[address]
		if member == nil {
			continue
		}
		changed = true
		delete(h.byAddress, address)
		delete(member.script.members, address)
		close(member.removed)
		if len(member.script.members) == 0 {
			delete(h.byHash, member.script.hash)
			removed = append(removed, member.script)
		}
		if h.sending == member {
			h.sent = make(chan struct{})
			sent = h.sent
		}
	}
	if changed {
		keep := 0
		for i := 0; i < h.size; i++ {
			index := (h.head + i) % len(h.queue)
			event := h.queue[index]
			if h.byAddress[event.watch.address] == event.watch {
				h.queue[(h.head+keep)%len(h.queue)] = event
				keep++
			}
		}
		for i := keep; i < h.size; i++ {
			h.queue[(h.head+i)%len(h.queue)] = queuedUpdate{}
		}
		h.size = keep
	}
	h.mu.Unlock()
	if sent != nil {
		<-sent
	}
	return removed
}

func (h *subscriptionHub) activate(session *transport, watch *scriptWatch, status ScriptStatus) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return h.err
	}
	watch.session = session
	watch.status = status
	return nil
}

func (h *subscriptionHub) snapshot() []*scriptWatch {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return nil
	}
	watches := make([]*scriptWatch, 0, len(h.byHash))
	for _, watch := range h.byHash {
		watches = append(watches, watch)
	}
	return watches
}

func (h *subscriptionHub) resume(session *transport, resynced bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.session = session
	if resynced && h.err == nil {
		for _, watch := range h.byHash {
			h.enqueue(watch, true)
		}
	}
}

func (h *subscriptionHub) notify(session *transport, method string, params json.RawMessage) error {
	if method != subscribeMethod {
		return nil
	}
	var arguments []json.RawMessage
	if err := json.Unmarshal(params, &arguments); err != nil || len(arguments) != 2 {
		return fmt.Errorf("%w: invalid scripthash notification parameters", ErrProtocol)
	}
	var hash ScriptHash
	if err := json.Unmarshal(arguments[0], &hash); err != nil {
		return fmt.Errorf("%w: invalid notification scripthash: %w", ErrProtocol, err)
	}
	status, err := parseStatus(arguments[1])
	if err != nil {
		return fmt.Errorf("%w: invalid notification status: %w", ErrProtocol, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	watch := h.byHash[hash]
	if h.err != nil || watch == nil || watch.session != session || watch.status == status {
		return nil
	}
	watch.status = status
	if h.session == session {
		h.enqueue(watch, false)
	}
	return nil
}

func (h *subscriptionHub) enqueue(watch *scriptWatch, resynced bool) {
	if h.err != nil {
		return
	}
	if len(watch.members) > h.maxPending-h.size {
		h.stopLocked(ErrSlowSubscriber)
		return
	}
	if h.queue == nil {
		h.queue = make([]queuedUpdate, h.maxPending)
	}
	for _, member := range watch.members {
		index := (h.head + h.size) % len(h.queue)
		h.queue[index] = queuedUpdate{watch: member, status: watch.status, resynced: resynced}
		h.size++
	}
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *subscriptionHub) stop(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopLocked(err)
	clear(h.byAddress)
	clear(h.byHash)
	h.session = nil
}

func (h *subscriptionHub) stopLocked(err error) {
	if h.err == nil {
		h.err = err
		h.queue = nil
		h.size = 0
		close(h.halt)
	}
}

func (h *subscriptionHub) deliver() {
	defer close(h.done)
	defer close(h.updates)
	for {
		h.mu.Lock()
		if h.err != nil {
			h.mu.Unlock()
			return
		}
		if h.size == 0 {
			h.mu.Unlock()
			select {
			case <-h.halt:
				return
			case <-h.wake:
			}
			continue
		}
		event := h.queue[h.head]
		h.queue[h.head] = queuedUpdate{}
		h.head = (h.head + 1) % len(h.queue)
		h.size--
		h.sending = event.watch
		h.mu.Unlock()

		select {
		case <-h.halt:
		case <-event.watch.removed:
		case h.updates <- AddressUpdate{event.watch.address, event.watch.script.hash, event.status, event.resynced}:
		}

		h.mu.Lock()
		h.sending = nil
		if h.sent != nil {
			close(h.sent)
			h.sent = nil
		}
		h.mu.Unlock()
	}
}
