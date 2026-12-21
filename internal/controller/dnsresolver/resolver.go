// Copyright 2026 Illumio, Inc. All Rights Reserved.

// Package dnsresolver keeps the IPv4 addresses of the DNS names used in policies.
//
// It queries every CoreDNS replica directly (found through the kube-dns
// EndpointSlices), keeps every IP in every answer, and refreshes each name on
// each replica when that replica's cached answer expires. An IP stays in a
// name's set until IPExpiryGrace after the last answer that returned it
// stopped being valid (its TTL ran out). Consumers read the sets with Get, and
// learn which names changed through Changed and TakeChanged.
package dnsresolver

import (
	"context"
	"net/netip"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
	"k8s.io/client-go/kubernetes"
)

const (
	// PollInterval is the interval at which a replica that reports a TTL of
	// 1 s or less is polled until it returns a fresh answer, and the first
	// wait after an error.
	PollInterval = 250 * time.Millisecond
	// IPExpiryGrace is how long an IP stays in a name's set after the last
	// answer that returned it stopped being valid (its TTL ran out). Counting
	// from the end of the TTL, not from the answer, leaves the same margin
	// for failed refreshes whatever the TTL: an IP with a TTL of 300 s is not
	// dropped by one refresh that times out at 299 s.
	IPExpiryGrace = 5 * time.Minute
	// MaxLookupInterval is the longest time between two lookups of a name on
	// one replica. It caps the wait after an answer with a long TTL, and the
	// backoff after errors, so a replica that recovers is used again within
	// this time.
	MaxLookupInterval = 5 * time.Minute
	// MinRetry is the shortest time before a name is looked up again on the
	// same replica after a negative answer (NXDOMAIN, or no IPv4 address).
	// CoreDNS caches every response for at least 5 s, so a retry sooner would
	// get the cached one.
	MinRetry = 5 * time.Second
	// MaxConcurrentLookups bounds the number of DNS queries in flight to one
	// replica. The limit is per replica, so a replica that does not answer
	// only delays its own lookups. It is high enough that a few slow names do
	// not hold every slot.
	MaxConcurrentLookups = 64
	// LookupTimeout bounds one DNS query, including a TCP retry.
	LookupTimeout = 2 * time.Second
)

// Status is the outcome of the most recent lookups of a name. Each replica's
// most recent lookup has an outcome, and the name's Status is the best of them,
// in the order below, so it doesn't change with the replica that answered last.
type Status int

const (
	// StatusOK means a replica's most recent lookup returned IPv4 addresses.
	// The zero Status is not valid: Get only returns names that have been
	// looked up.
	StatusOK Status = iota + 1
	// StatusNoAnswer means no replica's most recent lookup returned an IPv4
	// address, and at least one returned NXDOMAIN or no IPv4 address.
	StatusNoAnswer
	// StatusDNSError means every replica's most recent lookup failed: a
	// timeout, SERVFAIL or another error response. It is also the Status of a
	// name that no replica has finished a lookup of.
	StatusDNSError
)

func (s Status) String() string {
	switch s {
	case StatusOK:
		return "ok"
	case StatusNoAnswer:
		return "no_answer"
	case StatusDNSError:
		return "dns_error"
	default:
		return "unknown"
	}
}

// IP is an address in a name's set, with the time of the last answer that
// returned it.
type IP struct {
	Addr     netip.Addr
	LastSeen time.Time
}

// Result is the state of one name.
type Result struct {
	// IPs is the name's set, sorted by address. Empty if the name has no IPs.
	IPs []IP
	// Status is the best outcome across replicas of each one's latest
	// lookup. It explains an empty IPs.
	Status Status
}

// response is a DNS answer for one name.
type response struct {
	// ips are the IPv4 addresses in the answer. Empty for a negative answer.
	ips []netip.Addr
	// ttl is the lowest TTL in the answer, including CNAME records. For a
	// negative answer, it is the negative-caching TTL from the SOA record, or 0.
	ttl time.Duration
}

// queryFunc sends one query for name to a replica.
type queryFunc func(ctx context.Context, server replica, name string) (response, error)

// Resolver keeps the IPv4 addresses of registered names. Create it with New,
// start it with Run, and register names with Register.
type Resolver struct {
	logger    *zap.Logger
	clientset kubernetes.Interface
	query     queryFunc
	changedCh chan struct{}

	mutex sync.Mutex
	ctx   context.Context //nolint:containedctx // set by Run; parent of the lookup loops started later
	names map[string]*nameState
	// replicas are the current CoreDNS replicas.
	replicas map[replica]*replicaState
	// replicasKnown is set once the kube-dns EndpointSlices have been read, or
	// could not be read. Until then no name is ready, so that a name is not
	// taken as having no replica to query only because the read is pending.
	replicasKnown bool
	changed       map[string]struct{}

	// replicaLog is what logReplicas last logged, so that each state of the
	// replica set is logged once, including an empty set that never changes.
	replicaLog string
}

func newReplicaState() *replicaState {
	return &replicaState{sem: make(chan struct{}, MaxConcurrentLookups), answered: make(chan struct{})}
}

// replicaState is the state of one CoreDNS replica.
type replicaState struct {
	// sem limits the replica's lookups in flight to MaxConcurrentLookups.
	sem chan struct{}
	// answered is closed, and replaced, when a lookup on the replica
	// succeeds. A loop waiting after an error retries at once, once per run
	// of errors: after an outage of minutes the backoff is minutes too, and
	// the replica's new answers would be missed until it ends.
	answered chan struct{}
	// lastAnswer is when a lookup on the replica last succeeded.
	lastAnswer time.Time
}

// nameState is the state of one registered name.
type nameState struct {
	refs  int
	ips   map[netip.Addr]ipEntry
	loops map[replica]*loop
	ready bool
	// readyCh is closed when ready is set.
	readyCh chan struct{}
	expiry  *time.Timer
}

type ipEntry struct {
	lastSeen  time.Time
	expiresAt time.Time
}

// loop is the refresh loop of one name on one replica.
type loop struct {
	cancel context.CancelFunc
	// rs is the state of the replica when the loop started. A replica removed
	// and added again gets a new state, so a stale loop's answer does not
	// count for it.
	rs *replicaState
	// looked is set once the loop's first lookup has finished.
	looked bool
	// overdue is set when the name stops waiting for this replica's first
	// lookup: the lookup has not finished LookupTimeout after the loop
	// started (time queued for a slot included), and the replica is silent,
	// having answered no lookup, for any name, for LookupTimeout. A replica
	// that answers other names is busy, not down, and the name keeps waiting.
	overdue bool
	// deadline is the timer that checks for overdue.
	deadline *time.Timer
	// status is the outcome of the loop's most recent lookup.
	status Status
}

// New returns a Resolver that finds the CoreDNS replicas through clientset.
func New(logger *zap.Logger, clientset kubernetes.Interface) *Resolver {
	return newResolver(logger, clientset, newDNSQuerier().query)
}

func newResolver(logger *zap.Logger, clientset kubernetes.Interface, query queryFunc) *Resolver {
	return &Resolver{
		logger:    logger,
		clientset: clientset,
		query:     query,
		changedCh: make(chan struct{}, 1),
		names:     make(map[string]*nameState),
		replicas:  make(map[replica]*replicaState),
		changed:   make(map[string]struct{}),
	}
}

// Run watches the kube-dns EndpointSlices and runs the lookup loops until ctx
// is done. Names registered before Run are looked up once the replicas are
// known. Call Run once: the replicas and names are kept after ctx is done, and
// a second Run would not restart the lookups on the replicas already known.
func (r *Resolver) Run(ctx context.Context) {
	r.start(ctx)
	r.watchReplicas(ctx)
}

// start sets the context of the lookup loops. It runs before the replica
// watch, so no replica is known yet and no loop needs to start here.
func (r *Resolver) start(ctx context.Context) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	r.ctx = ctx
}

// Register adds a reference to name. A name not registered before is looked
// up on every replica at once. name must be lower-case, without a trailing dot.
func (r *Resolver) Register(name string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	st, ok := r.names[name]
	if !ok {
		st = &nameState{
			ips:     make(map[netip.Addr]ipEntry),
			loops:   make(map[replica]*loop),
			readyCh: make(chan struct{}),
		}
		r.names[name] = st

		// The expiry timer is created stopped, and reset to the earliest IP
		// expiry whenever the IPs change.
		st.expiry = time.AfterFunc(IPExpiryGrace, func() { r.expire(name, st) })
		st.expiry.Stop()

		for rep := range r.replicas {
			r.startLoopLocked(name, st, rep)
		}

		// With no replica to query, the name is ready at once.
		r.updateReadyLocked(name, st)
	}

	st.refs++
}

// Release removes a reference to name. When the last reference is released,
// the name's lookups stop and its IPs are dropped.
func (r *Resolver) Release(name string) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	st, ok := r.names[name]
	if !ok {
		return
	}

	st.refs--
	if st.refs > 0 {
		return
	}

	for _, l := range st.loops {
		l.cancel()
	}

	st.expiry.Stop()

	delete(r.names, name)
	delete(r.changed, name)
}

// Get returns the state of each name of one object, and true, once every name
// is ready (see Ready).
// Otherwise it returns nil and false: the object must be applied with all its
// names or not at all, because applying it without a name removes that name's
// IPs from the cluster. Names that are not registered are not ready.
func (r *Resolver) Get(names []string) (map[string]Result, bool) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	for _, name := range names {
		if st, ok := r.names[name]; !ok || !st.ready {
			return nil, false
		}
	}

	results := make(map[string]Result, len(names))

	for _, name := range names {
		st := r.names[name]

		ips := make([]IP, 0, len(st.ips))
		for addr, e := range st.ips {
			ips = append(ips, IP{Addr: addr, LastSeen: e.lastSeen})
		}

		slices.SortFunc(ips, func(a, b IP) int { return a.Addr.Compare(b.Addr) })

		results[name] = Result{IPs: ips, Status: st.bestStatus()}
	}

	return results, true
}

// bestStatus returns the best Status among the loops that have finished a
// lookup, or StatusDNSError if none has: every replica was removed, or every
// first lookup is overdue.
func (st *nameState) bestStatus() Status {
	best := StatusDNSError

	for _, l := range st.loops {
		if l.looked {
			best = min(best, l.status)
		}
	}

	return best
}

// Ready returns a channel that is closed when name is ready: the replicas are
// known, and on every replica its first lookup has finished, or the replica
// has been silent (no answer to any lookup) for LookupTimeout. With no
// replica to query, that is at once.
// It returns nil, which blocks forever, for a name that is not registered.
func (r *Resolver) Ready(name string) <-chan struct{} {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if st, ok := r.names[name]; ok {
		return st.readyCh
	}

	return nil
}

// Changed returns a channel that receives a value when at least one name has
// changed since the last TakeChanged. A name changes when it becomes ready
// (see Ready), and, once ready, when it gains an IP or loses an IP that
// expired.
func (r *Resolver) Changed() <-chan struct{} {
	return r.changedCh
}

// TakeChanged returns the names that changed since the last call, and clears them.
func (r *Resolver) TakeChanged() []string {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	names := make([]string, 0, len(r.changed))
	for name := range r.changed {
		names = append(names, name)
	}

	clear(r.changed)
	slices.Sort(names)

	return names
}

// signalLocked marks name as changed and wakes the consumer. It never blocks.
func (r *Resolver) signalLocked(name string) {
	r.changed[name] = struct{}{}

	select {
	case r.changedCh <- struct{}{}:
	default:
	}
}

// setReplicas replaces the set of CoreDNS replicas: loops on removed replicas
// stop, and every name is looked up at once on added replicas. The replicas
// are then known, so a name with no replica left to wait for becomes ready.
func (r *Resolver) setReplicas(replicas map[replica]struct{}) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	r.replicasKnown = true

	for rep := range r.replicas {
		if _, ok := replicas[rep]; ok {
			continue
		}

		for _, st := range r.names {
			if l, ok := st.loops[rep]; ok {
				l.cancel()
				delete(st.loops, rep)
			}
		}

		delete(r.replicas, rep)
	}

	for rep := range replicas {
		if _, ok := r.replicas[rep]; ok {
			continue
		}

		r.replicas[rep] = newReplicaState()

		for name, st := range r.names {
			r.startLoopLocked(name, st, rep)
		}
	}

	r.updateAllReadyLocked()
}

// replicasUnreadable marks the replicas as known, with none, if they have
// never been read: the EndpointSlices cannot be read, so names are ready with
// no IPs instead of waiting. Replicas read before are kept.
func (r *Resolver) replicasUnreadable() {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if r.replicasKnown {
		return
	}

	r.replicasKnown = true
	r.updateAllReadyLocked()
}

// startLoopLocked starts the refresh loop of name on rep, if Run has started.
func (r *Resolver) startLoopLocked(name string, st *nameState, rep replica) {
	if r.ctx == nil {
		return
	}

	// The loop is canceled through l.cancel on Release or when the replica is removed.
	ctx, cancel := context.WithCancel(r.ctx) //nolint:gosec // G118: cancel is kept in the loop
	l := &loop{cancel: cancel, rs: r.replicas[rep]}
	l.deadline = time.AfterFunc(LookupTimeout, func() { r.firstLookupOverdue(name, st, rep, l) })
	st.loops[rep] = l

	go r.runLoop(ctx, name, st, rep, l)
}

// runLoop looks up name on rep, records the result, and waits until the
// replica's cached answer is about to expire, or for the backoff after an
// error, until ctx is done.
func (r *Resolver) runLoop(ctx context.Context, name string, st *nameState, rep replica, l *loop) {
	backoff := time.Duration(0)
	// woken is set when a wait after an error was ended by another lookup's
	// answer, until the next success.
	woken := false

	for {
		// Taken before the lookup, so an answer during it is not missed.
		answered := r.answeredChan(l.rs)

		resp, err := r.lookup(ctx, l.rs.sem, rep, name)
		if ctx.Err() != nil {
			return
		}

		// The time the answer arrived. Both the IP times and the next lookup
		// are measured from it, so time spent waiting for the mutex in record
		// does not delay the refresh schedule.
		at := time.Now()

		status := lookupStatus(resp, err)

		var wait time.Duration

		switch status {
		case StatusDNSError:
			backoff = nextBackoff(backoff)
			wait = backoff

			r.logger.Debug("DNS lookup failed",
				zap.String("name", name),
				zap.Stringer("server", rep),
				zap.Duration("retry_in", wait),
				zap.Error(err),
			)
		case StatusNoAnswer:
			backoff, woken = 0, false
			wait = min(max(resp.ttl, MinRetry), MaxLookupInterval)
		case StatusOK:
			backoff, woken = 0, false
			// CoreDNS reports the original TTL minus the whole seconds elapsed
			// (the elapsed time is rounded down), so the cached answer expires
			// between TTL - 1 s and TTL from now. Querying at TTL - 1 s, the
			// earliest possible expiry, and then every PollInterval gets the
			// new answer within about PollInterval of the expiry.
			wait = min(max(resp.ttl-time.Second, PollInterval), MaxLookupInterval)
		}

		if !r.record(name, st, rep, l, at, resp, status) {
			return
		}

		// Only a wait after an error ends when another lookup on the replica
		// succeeds, and only once per run of errors: a name that keeps
		// failing on a replica that answers others keeps its backoff.
		if status != StatusDNSError || woken {
			answered = nil
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(at.Add(wait))):
		case <-answered:
			woken = true
		}
	}
}

// lookupStatus returns the outcome of one lookup.
func lookupStatus(resp response, err error) Status {
	switch {
	case err != nil:
		return StatusDNSError
	case len(resp.ips) == 0:
		return StatusNoAnswer
	default:
		return StatusOK
	}
}

func (r *Resolver) answeredChan(rs *replicaState) <-chan struct{} {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	return rs.answered
}

// nextBackoff returns the wait after an error (timeout, SERVFAIL), given the
// wait after the previous error in a row (0 for none): PollInterval, doubling
// up to MaxLookupInterval. The short first wait matters: one lost packet must
// not hide the answer a workload's query puts in the cache meanwhile.
func nextBackoff(prev time.Duration) time.Duration {
	if prev == 0 {
		return PollInterval
	}

	return min(2*prev, MaxLookupInterval)
}

// lookup sends one query, bounded by the replica's concurrency limit (sem)
// and LookupTimeout.
func (r *Resolver) lookup(ctx context.Context, sem chan struct{}, rep replica, name string) (response, error) {
	select {
	case <-ctx.Done():
		return response{}, ctx.Err()
	case sem <- struct{}{}:
	}

	defer func() { <-sem }()

	ctx, cancel := context.WithTimeout(ctx, LookupTimeout)
	defer cancel()

	return r.query(ctx, rep, name)
}

// record merges one lookup result, with its status, received at time at,
// into the name's state. It returns false if the loop is stale: the name was
// released, or the replica removed.
func (r *Resolver) record(
	name string, st *nameState, rep replica, l *loop, at time.Time, resp response, status Status,
) bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	// An answer counts for the replica even if the loop is stale. Loops that
	// get answers at about the same time can record them in any order.
	if status != StatusDNSError {
		l.rs.lastAnswer = later(l.rs.lastAnswer, at)

		close(l.rs.answered)
		l.rs.answered = make(chan struct{})
	}

	if r.names[name] != st || st.loops[rep] != l {
		return false
	}

	l.status = status
	changed := false

	if status == StatusOK {
		expiresAt := at.Add(resp.ttl + IPExpiryGrace)

		for _, addr := range resp.ips {
			e, ok := st.ips[addr]
			if !ok {
				changed = true
			}

			st.ips[addr] = ipEntry{lastSeen: at, expiresAt: later(e.expiresAt, expiresAt)}
		}

		r.scheduleExpiryLocked(st)
	}

	if !l.looked {
		l.looked = true
		l.deadline.Stop()

		r.updateReadyLocked(name, st) // signals the name when it becomes ready
	}

	// A name that is not ready is not signaled: Get refuses it, and the IPs
	// gained before are included when it becomes ready, which is signaled.
	if changed && st.ready {
		r.signalLocked(name)
	}

	return true
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}

	return b
}

// updateReadyLocked marks the name ready, and signals it, once the replicas
// are known and every running loop has finished its first lookup, or is
// overdue. With no replica to query, that is at once.
func (r *Resolver) updateReadyLocked(name string, st *nameState) {
	if st.ready || !r.replicasKnown {
		return
	}

	for _, l := range st.loops {
		if !l.looked && !l.overdue {
			return
		}
	}

	st.ready = true
	close(st.readyCh)

	r.signalLocked(name)
}

// firstLookupOverdue runs when the loop's first lookup has not finished
// after LookupTimeout. If the replica answered any lookup in the last
// LookupTimeout, it is busy, not down: the name keeps waiting, and this
// checks again LookupTimeout after the replica's latest answer. Otherwise the
// replica is silent: the name stops waiting for it.
func (r *Resolver) firstLookupOverdue(name string, st *nameState, rep replica, l *loop) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if r.names[name] != st || st.loops[rep] != l || l.looked {
		return
	}

	if next := l.rs.lastAnswer.Add(LookupTimeout); time.Now().Before(next) {
		l.deadline.Reset(time.Until(next))

		return
	}

	l.overdue = true

	r.updateReadyLocked(name, st)
}

// updateAllReadyLocked checks the readiness of every name that is not ready.
func (r *Resolver) updateAllReadyLocked() {
	for name, st := range r.names {
		r.updateReadyLocked(name, st)
	}
}

// scheduleExpiryLocked sets the name's timer to its earliest IP expiry.
func (r *Resolver) scheduleExpiryLocked(st *nameState) {
	var next time.Time
	for _, e := range st.ips {
		if next.IsZero() || e.expiresAt.Before(next) {
			next = e.expiresAt
		}
	}

	if next.IsZero() {
		return
	}

	st.expiry.Reset(time.Until(next))
}

// expire removes the name's expired IPs, signals the name if any were removed,
// and schedules the next expiry.
func (r *Resolver) expire(name string, st *nameState) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if r.names[name] != st {
		return
	}

	now := time.Now()
	removed := false

	for addr, e := range st.ips {
		if !e.expiresAt.After(now) {
			delete(st.ips, addr)

			removed = true
		}
	}

	// As in record, a name that is not ready is not signaled.
	if removed && st.ready {
		r.signalLocked(name)
	}

	r.scheduleExpiryLocked(st)
}
