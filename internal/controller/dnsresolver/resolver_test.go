// Copyright 2026 Illumio, Inc. All Rights Reserved.

package dnsresolver

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const testName = "b-ingress.internal.example.com"

var (
	replica1 = netip.MustParseAddrPort("10.0.0.10:53")
	replica2 = netip.MustParseAddrPort("10.0.0.11:53")
)

type answerFunc func(ctx context.Context, server replica) (response, error)

type queryRecord struct {
	server replica
	name   string
	at     time.Duration
}

// fakeDNS answers queries from per-name functions and records every query.
type fakeDNS struct {
	start time.Time

	mutex       sync.Mutex
	answers     map[string]answerFunc
	queries     []queryRecord
	inFlight    map[replica]int
	maxInFlight map[replica]int
}

func newFakeDNS() *fakeDNS {
	return &fakeDNS{
		start:       time.Now(),
		answers:     make(map[string]answerFunc),
		inFlight:    make(map[replica]int),
		maxInFlight: make(map[replica]int),
	}
}

func (f *fakeDNS) set(name string, fn answerFunc) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	f.answers[name] = fn
}

func (f *fakeDNS) query(ctx context.Context, server replica, name string) (response, error) {
	f.mutex.Lock()
	f.queries = append(f.queries, queryRecord{server: server, name: name, at: time.Since(f.start)})
	fn := f.answers[name]
	f.inFlight[server]++
	f.maxInFlight[server] = max(f.maxInFlight[server], f.inFlight[server])
	f.mutex.Unlock()

	defer func() {
		f.mutex.Lock()
		f.inFlight[server]--
		f.mutex.Unlock()
	}()

	if fn == nil {
		return response{}, errors.New("no answer configured")
	}

	return fn(ctx, server)
}

// queryTimes returns the times of the queries for testName on server, since the
// fake was created.
func (f *fakeDNS) queryTimes(server replica) []time.Duration {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	var times []time.Duration

	for _, q := range f.queries {
		if q.name == testName && q.server == server {
			times = append(times, q.at)
		}
	}

	return times
}

// countQueries returns the number of queries, for any name, sent to server at
// the given time since the fake was created.
func (f *fakeDNS) countQueries(server replica, at time.Duration) int {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	n := 0

	for _, q := range f.queries {
		if q.server == server && q.at == at {
			n++
		}
	}

	return n
}

func answer(ttl time.Duration, ips ...string) answerFunc {
	addrs := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		addrs = append(addrs, netip.MustParseAddr(ip))
	}

	return func(context.Context, replica) (response, error) {
		return response{ips: addrs, ttl: ttl}, nil
	}
}

func replicaSet(replicas ...replica) map[replica]struct{} {
	set := make(map[replica]struct{}, len(replicas))
	for _, rep := range replicas {
		set[rep] = struct{}{}
	}

	return set
}

func addrsOf(res Result) []string {
	addrs := make([]string, 0, len(res.IPs))
	for _, ip := range res.IPs {
		addrs = append(addrs, ip.Addr.String())
	}

	return addrs
}

// startResolver starts a resolver on the fake and returns it. The resolver
// stops when the test ends.
func startResolver(t *testing.T, f *fakeDNS, replicas ...replica) *Resolver {
	t.Helper()

	r := newResolver(zap.NewNop(), nil, f.query)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	r.start(ctx)
	r.setReplicas(replicaSet(replicas...))

	return r
}

// addLoop adds a loop of st on rep, and rep to the replicas, as
// startLoopLocked does, without starting a goroutine. For tests that call
// record directly.
func addLoop(r *Resolver, st *nameState, rep replica) *loop {
	if r.replicas[rep] == nil {
		r.replicas[rep] = newReplicaState()
	}

	l := &loop{cancel: func() {}, rs: r.replicas[rep], deadline: time.AfterFunc(time.Hour, func() {})}
	l.deadline.Stop()
	st.loops[rep] = l

	return l
}

func getOne(t *testing.T, r *Resolver) (Result, bool) {
	t.Helper()

	results, ready := r.Get([]string{testName})

	return results[testName], ready
}

func TestFirstLookupOnEveryReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		one := answer(30*time.Second, "10.20.89.10")
		both := answer(30*time.Second, "10.20.104.183", "10.20.89.10")

		f.set(testName, func(ctx context.Context, server replica) (response, error) {
			if server == replica1 {
				return one(ctx, server)
			}

			return both(ctx, server)
		})

		r := startResolver(t, f, replica1, replica2)
		r.Register(testName)
		synctest.Wait()

		res, ready := getOne(t, r)
		require.True(t, ready)
		assert.Equal(t, []string{"10.20.89.10", "10.20.104.183"}, addrsOf(res))
		assert.Equal(t, StatusOK, res.Status)

		select {
		case <-r.Changed():
		default:
			t.Fatal("expected a change signal")
		}

		assert.Equal(t, []string{testName}, r.TakeChanged())
		assert.Empty(t, r.TakeChanged())
	})
}

// A name is ready, its Ready channel closed and its change signaled, only
// when every replica has finished its first lookup, even if the first
// replica's answer already brought IPs.
func TestReadyWhenEveryReplicaHasLooked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		ok := answer(30*time.Second, "10.20.89.10")

		f.set(testName, func(ctx context.Context, server replica) (response, error) {
			if server == replica2 {
				time.Sleep(time.Second)
			}

			return ok(ctx, server)
		})

		r := startResolver(t, f, replica1, replica2)
		assert.Nil(t, r.Ready(testName), "a name that is not registered")

		r.Register(testName)
		ready := r.Ready(testName)

		synctest.Wait()

		// replica1 has answered, replica2 has not.
		require.Len(t, f.queryTimes(replica1), 1)

		_, isReady := getOne(t, r)
		assert.False(t, isReady)
		assert.Empty(t, r.TakeChanged())

		select {
		case <-ready:
			t.Fatal("Ready closed before every replica finished")
		case <-r.Changed():
			t.Fatal("change signaled before the name is ready")
		default:
		}

		time.Sleep(time.Second)
		synctest.Wait()

		select {
		case <-ready:
		default:
			t.Fatal("Ready not closed after every replica finished")
		}

		_, isReady = getOne(t, r)
		assert.True(t, isReady)
		assert.Equal(t, []string{testName}, r.TakeChanged())
		assert.Equal(t, ready, r.Ready(testName), "the same channel, closed for good")
	})
}

func TestReadyAtOnceWithNoReplicas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, answer(30*time.Second, "10.20.89.10"))

		// The EndpointSlices were read, and list no ready replica.
		r := startResolver(t, f)
		r.Register(testName)

		res, ready := getOne(t, r)
		assert.True(t, ready)
		assert.Empty(t, res.IPs)
		assert.Equal(t, StatusDNSError, res.Status)
		assert.Equal(t, []string{testName}, r.TakeChanged())

		// A replica that appears later is queried, and its IPs are signaled.
		r.setReplicas(replicaSet(replica1))
		synctest.Wait()

		res, _ = getOne(t, r)
		assert.Equal(t, []string{"10.20.89.10"}, addrsOf(res))
		assert.Equal(t, []string{testName}, r.TakeChanged())
	})
}

func TestReadyWhenReplicasAreUnreadable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResolver(zap.NewNop(), nil, newFakeDNS().query)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		r.start(ctx)
		r.Register(testName)

		_, ready := getOne(t, r)
		require.False(t, ready)

		r.replicasUnreadable()

		_, ready = getOne(t, r)
		assert.True(t, ready)
	})
}

func TestUnreadableKeepsReplicasReadBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, answer(30*time.Second, "10.20.89.10"))

		r := startResolver(t, f, replica1)

		// The permission is lost after a successful read: replica1 is kept.
		r.replicasUnreadable()
		r.Register(testName)
		synctest.Wait()

		res, ready := getOne(t, r)
		assert.True(t, ready)
		assert.Equal(t, []string{"10.20.89.10"}, addrsOf(res))
	})
}

func TestRegisterBeforeStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, answer(30*time.Second, "10.20.89.10"))

		// As in Run: the name is registered before start, and the replicas
		// arrive from the watch after it.
		r := newResolver(zap.NewNop(), nil, f.query)
		r.Register(testName)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		r.start(ctx)
		time.Sleep(time.Minute)
		assert.Empty(t, f.queryTimes(replica1))

		// Not ready until the replicas are known.
		_, ready := getOne(t, r)
		assert.False(t, ready)
		assert.Empty(t, r.TakeChanged())

		r.setReplicas(replicaSet(replica1))
		synctest.Wait()
		assert.Equal(t, []time.Duration{time.Minute}, f.queryTimes(replica1))

		_, ready = getOne(t, r)
		assert.True(t, ready)
	})
}

func TestGetUnregisteredName(t *testing.T) {
	r := newResolver(zap.NewNop(), nil, newFakeDNS().query)

	results, ready := r.Get([]string{testName})
	assert.False(t, ready)
	assert.Empty(t, results)
}

func TestGetIsAllOrNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slowName = "slow.example.com"

		f := newFakeDNS()
		f.set(testName, answer(30*time.Second, "10.20.89.10"))
		f.set(slowName, func(ctx context.Context, _ replica) (response, error) {
			<-ctx.Done()

			return response{}, ctx.Err()
		})

		r := startResolver(t, f, replica1)
		r.Register(testName)
		r.Register(slowName)
		synctest.Wait()

		// testName is ready, slowName is not: no partial results.
		results, ready := r.Get([]string{testName, slowName})
		assert.False(t, ready)
		assert.Nil(t, results)

		// After the timeout, slowName is ready with a DNS error.
		time.Sleep(LookupTimeout)
		synctest.Wait()

		results, ready = r.Get([]string{testName, slowName})
		require.True(t, ready)
		assert.Equal(t, []string{"10.20.89.10"}, addrsOf(results[testName]))
		assert.Empty(t, results[slowName].IPs)
		assert.Equal(t, StatusDNSError, results[slowName].Status)
	})
}

func TestRefreshSchedule(t *testing.T) {
	tests := []struct {
		name   string
		answer answerFunc
		run    time.Duration
		want   []time.Duration
	}{
		{"at TTL - 1 s", answer(30*time.Second, "10.20.89.10"), time.Minute,
			[]time.Duration{0, 29 * time.Second, 58 * time.Second}},
		{"polls when the TTL is low", answer(time.Second, "10.20.89.10"), time.Second,
			[]time.Duration{0, 250 * time.Millisecond, 500 * time.Millisecond, 750 * time.Millisecond, time.Second}},
		{"a long TTL is capped", answer(time.Hour, "10.20.89.10"), 6 * time.Minute,
			[]time.Duration{0, MaxLookupInterval}},
		{"negative answer: MinRetry", answer(0), 11 * time.Second,
			[]time.Duration{0, MinRetry, 2 * MinRetry}},
		{"negative answer: its TTL if longer", answer(time.Minute), time.Minute + 10*time.Second,
			[]time.Duration{0, time.Minute}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeDNS()
				f.set(testName, tt.answer)

				r := startResolver(t, f, replica1)
				r.Register(testName)
				time.Sleep(tt.run)
				synctest.Wait()

				assert.Equal(t, tt.want, f.queryTimes(replica1))
			})
		})
	}
}

// The IP's times are measured from when the answer arrived, not from when
// record ran, so time spent waiting for the mutex does not shift them.
func TestRecordUsesReceiveTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResolver(zap.NewNop(), nil, newFakeDNS().query)
		r.Register(testName)

		st := r.names[testName]
		l := addLoop(r, st, replica1)

		at := time.Now()

		time.Sleep(500 * time.Millisecond) // as if record waited for the mutex

		resp := response{ips: []netip.Addr{netip.MustParseAddr("10.20.89.10")}, ttl: 30 * time.Second}
		require.True(t, r.record(testName, st, replica1, l, at, resp, StatusOK))

		entry := st.ips[netip.MustParseAddr("10.20.89.10")]
		assert.Equal(t, at, entry.lastSeen)
		assert.Equal(t, at.Add(30*time.Second+IPExpiryGrace), entry.expiresAt)

		r.Release(testName)
	})
}

func TestNoSignalOnExpiryBeforeReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResolver(zap.NewNop(), nil, newFakeDNS().query)
		r.Register(testName)

		st := r.names[testName]
		l1 := addLoop(r, st, replica1)
		l2 := addLoop(r, st, replica2)
		r.replicasKnown = true // as if replica1 and replica2 had been read

		// replica1 answers; replica2 has not finished its first lookup.
		resp := response{ips: []netip.Addr{netip.MustParseAddr("10.20.89.10")}, ttl: 30 * time.Second}
		require.True(t, r.record(testName, st, replica1, l1, time.Now(), resp, StatusOK))

		// The IP expires while the name is not ready: it is removed, unsignaled.
		time.Sleep(30*time.Second + IPExpiryGrace + time.Second)
		synctest.Wait()

		assert.Empty(t, st.ips)
		assert.Empty(t, r.TakeChanged())

		// The name becomes ready when replica2 finishes, and is signaled then.
		require.True(t, r.record(testName, st, replica2, l2, time.Now(), response{}, StatusNoAnswer))
		assert.Equal(t, []string{testName}, r.TakeChanged())

		r.Release(testName)
	})
}

func TestStatusIsBestOfReplicas(t *testing.T) {
	ip := response{ips: []netip.Addr{netip.MustParseAddr("10.20.89.10")}, ttl: 30 * time.Second}

	type outcome struct {
		resp   response
		status Status
	}

	ok := outcome{resp: ip, status: StatusOK}
	noAnswer := outcome{status: StatusNoAnswer}
	failed := outcome{status: StatusDNSError}

	tests := []struct {
		name     string
		replica1 outcome
		replica2 outcome
		want     Status
	}{
		{"ok beats an error", ok, failed, StatusOK},
		{"ok beats no answer", ok, noAnswer, StatusOK},
		{"no answer beats an error", noAnswer, failed, StatusNoAnswer},
		{"every replica fails", failed, failed, StatusDNSError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newResolver(zap.NewNop(), nil, newFakeDNS().query)
			r.Register(testName)

			st := r.names[testName]
			l1 := addLoop(r, st, replica1)
			l2 := addLoop(r, st, replica2)
			r.replicasKnown = true // as if replica1 and replica2 had been read

			// The answers arrive in both orders: the last one doesn't decide.
			require.True(t, r.record(testName, st, replica1, l1, time.Now(), tt.replica1.resp, tt.replica1.status))
			require.True(t, r.record(testName, st, replica2, l2, time.Now(), tt.replica2.resp, tt.replica2.status))

			res, ready := getOne(t, r)
			require.True(t, ready)
			assert.Equal(t, tt.want, res.Status)

			require.True(t, r.record(testName, st, replica1, l1, time.Now(), tt.replica1.resp, tt.replica1.status))

			res, _ = getOne(t, r)
			assert.Equal(t, tt.want, res.Status)

			// With no replica left, the name keeps its IPs but has no answer.
			delete(st.loops, replica1)
			delete(st.loops, replica2)

			res, _ = getOne(t, r)
			assert.Equal(t, StatusDNSError, res.Status)

			r.Release(testName)
		})
	}
}

func TestSignalsOnlyWhenAnIPIsGained(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, answer(30*time.Second, "10.20.89.10"))

		r := startResolver(t, f, replica1)
		r.Register(testName)
		synctest.Wait()
		require.Equal(t, []string{testName}, r.TakeChanged())

		// Same answer: no signal.
		time.Sleep(30 * time.Second)
		assert.Empty(t, r.TakeChanged())

		// A new IP: signal.
		f.set(testName, answer(30*time.Second, "10.20.104.183"))
		time.Sleep(30 * time.Second)
		assert.Equal(t, []string{testName}, r.TakeChanged())

		res, _ := getOne(t, r)
		assert.Equal(t, []string{"10.20.89.10", "10.20.104.183"}, addrsOf(res))
	})
}

func TestIPExpiresAfterTTLPlusGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, answer(30*time.Second, "10.20.89.10"))

		r := startResolver(t, f, replica1)
		r.Register(testName)
		synctest.Wait()

		// From the refresh at 29 s on, only the new IP is returned. The old IP
		// was last returned at 0 s with a TTL of 30 s: it expires at 30 s +
		// IPExpiryGrace.
		f.set(testName, answer(30*time.Second, "10.20.104.183"))
		time.Sleep(30*time.Second + IPExpiryGrace - time.Second)

		res, _ := getOne(t, r)
		assert.Equal(t, []string{"10.20.89.10", "10.20.104.183"}, addrsOf(res))
		r.TakeChanged()

		time.Sleep(2 * time.Second)

		res, _ = getOne(t, r)
		assert.Equal(t, []string{"10.20.104.183"}, addrsOf(res))
		assert.Equal(t, []string{testName}, r.TakeChanged())
	})
}

// With a TTL of 300 s, the refresh is due at 299 s. One that times out must
// not drop an IP whose record never changed.
func TestLongTTLRefreshTimeoutKeepsIPs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var queries atomic.Int32

		f := newFakeDNS()
		f.set(testName, func(ctx context.Context, _ replica) (response, error) {
			if queries.Add(1) == 2 { // the refresh at 299 s is lost
				<-ctx.Done()

				return response{}, ctx.Err()
			}

			return answer(300*time.Second, "10.20.89.10")(ctx, replica1)
		})

		r := startResolver(t, f, replica1)
		r.Register(testName)
		synctest.Wait()
		require.Equal(t, []string{testName}, r.TakeChanged())

		// Past the old expiry (300 s), during the timeout and before the retry.
		time.Sleep(299*time.Second + LookupTimeout)
		synctest.Wait()

		res, _ := getOne(t, r)
		assert.Equal(t, []string{"10.20.89.10"}, addrsOf(res))
		assert.Empty(t, r.TakeChanged(), "the IP was never removed")

		time.Sleep(PollInterval)
		synctest.Wait()
		assert.Len(t, f.queryTimes(replica1), 3, "the retry re-sees the IP")
		assert.Empty(t, r.TakeChanged())
	})
}

func TestIPExpiresAfterLongTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, answer(10*time.Minute, "10.20.89.10"))

		r := startResolver(t, f, replica1)
		r.Register(testName)
		synctest.Wait()

		f.set(testName, answer(30*time.Second, "10.20.104.183"))
		time.Sleep(10*time.Minute + IPExpiryGrace - time.Second)

		res, _ := getOne(t, r)
		assert.Contains(t, addrsOf(res), "10.20.89.10")

		time.Sleep(2 * time.Second)

		res, _ = getOne(t, r)
		assert.Equal(t, []string{"10.20.104.183"}, addrsOf(res))
	})
}

func TestErrorBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, func(context.Context, replica) (response, error) {
			return response{}, errors.New("SERVFAIL")
		})

		r := startResolver(t, f, replica1)
		r.Register(testName)
		synctest.Wait()

		res, ready := getOne(t, r)
		require.True(t, ready, "a failed first lookup still finishes the first lookup")
		assert.Equal(t, StatusDNSError, res.Status)
		assert.Equal(t, []string{testName}, r.TakeChanged())

		// The wait starts at PollInterval and doubles: 250 ms, 500 ms, 1 s...
		time.Sleep(40 * time.Second)

		ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
		assert.Equal(t,
			[]time.Duration{0, ms(250), ms(750), ms(1750), ms(3750), ms(7750), ms(15750), ms(31750)},
			f.queryTimes(replica1))

		// A success resets the backoff.
		f.set(testName, answer(30*time.Second, "10.20.89.10"))
		time.Sleep(70 * time.Second)

		times := f.queryTimes(replica1)
		assert.Equal(t, []time.Duration{ms(63750), ms(92750)}, times[8:])

		// The wait is capped at MaxLookupInterval.
		assert.Equal(t, MaxLookupInterval, nextBackoff(MaxLookupInterval))
	})
}

// A poll at expiry that is lost (times out) is retried after PollInterval,
// so the answer a workload's query put in the cache meanwhile is seen.
func TestLostPollAtExpiryIsRetriedSoon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()

		var queries atomic.Int32

		f.set(testName, func(ctx context.Context, _ replica) (response, error) {
			switch queries.Add(1) {
			case 1: // the cached answer is about to expire
				return answer(time.Second, "10.20.89.10")(ctx, replica1)
			case 2: // the poll at expiry is lost
				<-ctx.Done()

				return response{}, ctx.Err()
			default: // the answer a workload's query put in the cache
				return answer(5*time.Second, "10.20.89.11")(ctx, replica1)
			}
		})

		r := startResolver(t, f, replica1)
		r.Register(testName)
		synctest.Wait()
		require.Equal(t, []string{testName}, r.TakeChanged())

		time.Sleep(PollInterval + LookupTimeout + PollInterval)
		synctest.Wait()

		assert.Equal(t, []time.Duration{0, PollInterval, PollInterval + LookupTimeout + PollInterval},
			f.queryTimes(replica1))

		res, _ := getOne(t, r)
		assert.Contains(t, addrsOf(res), "10.20.89.11")
		assert.Equal(t, []string{testName}, r.TakeChanged())
	})
}

// A name that resolved and then fails, or returns NXDOMAIN (for example a
// deleted record), keeps its IPs until they expire, and is only signaled at
// expiry.
func TestIPsKeptUntilExpiry(t *testing.T) {
	tests := []struct {
		name   string
		answer answerFunc
		status Status
	}{
		{"error", func(context.Context, replica) (response, error) { return response{}, errors.New("SERVFAIL") }, StatusDNSError},
		{"negative answer", answer(30 * time.Second), StatusNoAnswer},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeDNS()
				f.set(testName, answer(30*time.Second, "10.20.89.10"))

				r := startResolver(t, f, replica1)
				r.Register(testName)
				synctest.Wait()
				require.Equal(t, []string{testName}, r.TakeChanged())

				f.set(testName, tt.answer)
				time.Sleep(time.Minute)

				res, _ := getOne(t, r)
				assert.Equal(t, []string{"10.20.89.10"}, addrsOf(res))
				assert.Equal(t, tt.status, res.Status)
				assert.Empty(t, r.TakeChanged(), "a status change alone is not signaled")

				time.Sleep(IPExpiryGrace)

				res, _ = getOne(t, r)
				assert.Empty(t, res.IPs)
				assert.Equal(t, tt.status, res.Status)
				assert.Equal(t, []string{testName}, r.TakeChanged())
			})
		})
	}
}

func TestTimeoutFinishesFirstLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, func(ctx context.Context, _ replica) (response, error) {
			<-ctx.Done()

			return response{}, ctx.Err()
		})

		r := startResolver(t, f, replica1, replica2)
		r.Register(testName)
		time.Sleep(LookupTimeout - time.Millisecond)

		_, ready := getOne(t, r)
		assert.False(t, ready)

		// Every replica times out: ready, with no IPs.
		time.Sleep(time.Millisecond)
		synctest.Wait()

		res, ready := getOne(t, r)
		assert.True(t, ready)
		assert.Empty(t, res.IPs)
		assert.Equal(t, StatusDNSError, res.Status)
	})
}

func TestReleaseStopsLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, answer(30*time.Second, "10.20.89.10"))

		r := startResolver(t, f, replica1)
		r.Register(testName)
		r.Register(testName)
		synctest.Wait()

		r.Release(testName)
		time.Sleep(30 * time.Second)
		assert.Len(t, f.queryTimes(replica1), 2, "still registered once")

		r.Release(testName)
		time.Sleep(time.Minute)
		assert.Len(t, f.queryTimes(replica1), 2)
		assert.NotContains(t, r.TakeChanged(), testName)

		_, ready := getOne(t, r)
		assert.False(t, ready)

		// Registering again starts from scratch.
		r.Register(testName)
		synctest.Wait()
		assert.Len(t, f.queryTimes(replica1), 3)
		_, ready = getOne(t, r)
		assert.True(t, ready)

		r.Release("not-registered.example.com")
	})
}

func TestReplicaChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, answer(30*time.Second, "10.20.89.10"))

		r := startResolver(t, f, replica1)
		r.Register(testName)
		time.Sleep(10 * time.Second)

		// A new replica is queried at once.
		r.setReplicas(replicaSet(replica1, replica2))
		synctest.Wait()
		assert.Equal(t, []time.Duration{10 * time.Second}, f.queryTimes(replica2))

		// A removed replica is not queried anymore.
		r.setReplicas(replicaSet(replica2))
		time.Sleep(time.Minute)
		assert.Equal(t, []time.Duration{0}, f.queryTimes(replica1))
		assert.Len(t, f.queryTimes(replica2), 3)
	})
}

func TestReadyWhenPendingReplicaIsRemoved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, func(ctx context.Context, server replica) (response, error) {
			if server == replica2 {
				<-ctx.Done()

				return response{}, ctx.Err()
			}

			return response{ips: []netip.Addr{netip.MustParseAddr("10.20.89.10")}, ttl: 30 * time.Second}, nil
		})

		r := startResolver(t, f, replica1, replica2)
		r.Register(testName)
		synctest.Wait()

		_, ready := getOne(t, r)
		require.False(t, ready)

		r.setReplicas(replicaSet(replica1))

		_, ready = getOne(t, r)
		assert.True(t, ready)
		assert.Equal(t, []string{testName}, r.TakeChanged())
	})
}

func TestConcurrencyLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		r := startResolver(t, f, replica1, replica2)
		n := MaxConcurrentLookups + 4

		for i := range n {
			name := "name" + strconv.Itoa(i) + ".example.com"
			f.set(name, func(context.Context, replica) (response, error) {
				time.Sleep(time.Second)

				return response{ips: []netip.Addr{netip.MustParseAddr("10.20.89.10")}, ttl: 30 * time.Second}, nil
			})
			r.Register(name)
		}

		time.Sleep(10 * time.Second)

		f.mutex.Lock()
		defer f.mutex.Unlock()

		assert.Equal(t, MaxConcurrentLookups, f.maxInFlight[replica1])
		assert.Equal(t, MaxConcurrentLookups, f.maxInFlight[replica2])
		assert.Len(t, f.queries, 2*n)
	})
}

// One name that times out does not make another name ready before its own
// lookup has finished or run for LookupTimeout, even when the replica has
// answered nothing else lately.
func TestSlowNameDoesNotMakeOthersReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			slowName = "slow.example.com"
			newName  = "new.example.com"
		)

		f := newFakeDNS()
		f.set(testName, answer(30*time.Second, "10.20.89.10"))
		f.set(slowName, func(ctx context.Context, _ replica) (response, error) {
			<-ctx.Done()

			return response{}, ctx.Err()
		})
		f.set(newName, func(ctx context.Context, server replica) (response, error) {
			time.Sleep(time.Second)

			return answer(30*time.Second, "10.20.104.183")(ctx, server)
		})

		r := startResolver(t, f, replica1)
		r.Register(testName)
		r.Register(slowName)
		time.Sleep(10 * time.Second)

		r.Register(newName)
		time.Sleep(time.Second - time.Millisecond)

		_, ready := r.Get([]string{newName})
		assert.False(t, ready, "waits for its own lookup")

		time.Sleep(time.Millisecond)
		synctest.Wait()

		results, ready := r.Get([]string{newName})
		require.True(t, ready)
		assert.Equal(t, []string{"10.20.104.183"}, addrsOf(results[newName]))
	})
}

// A name that keeps failing on a replica that answers other names retries
// early once, then keeps its backoff: the other names' answers do not wake it
// at each refresh.
func TestFailingNameRetriesEarlyOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, func(ctx context.Context, _ replica) (response, error) {
			<-ctx.Done()

			return response{}, ctx.Err()
		})
		f.set("healthy.example.com", answer(30*time.Second, "10.20.89.10"))

		r := startResolver(t, f, replica1)
		r.Register(testName)
		r.Register("healthy.example.com")
		time.Sleep(10 * time.Minute)

		// Backoff alone: lookups at 0, 2.25 s, 4.75 s ... 533.75 s, 12 in 10
		// minutes. One early retry adds one; a wake-up at each of the healthy
		// name's 20 refreshes would add about 20.
		n := len(f.queryTimes(replica1))
		assert.GreaterOrEqual(t, n, 12)
		assert.LessOrEqual(t, n, 13)
	})
}

// After an outage of minutes, the loops' backoff is minutes too. When the
// replica answers again, the loops waiting after an error retry at once.
func TestRecoveredReplicaIsQueriedAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const otherName = "other.example.com"

		var down atomic.Bool
		down.Store(true)

		fn := func(ctx context.Context, server replica) (response, error) {
			if down.Load() {
				<-ctx.Done()

				return response{}, ctx.Err()
			}

			return answer(30*time.Second, "10.20.89.10")(ctx, server)
		}

		f := newFakeDNS()
		f.set(testName, fn)
		f.set(otherName, fn)

		r := startResolver(t, f, replica1)
		r.Register(testName)

		// Lookups start at 0, 2.25 s, 4.75 s ... 275.75 s, 533.75 s: at 10 min
		// the loop waits until 835.75 s.
		time.Sleep(10 * time.Minute)
		synctest.Wait()

		// The replica answers again: a new name's lookup shows it.
		down.Store(false)
		r.Register(otherName)
		synctest.Wait()

		assert.Equal(t, 2, f.countQueries(replica1, 10*time.Minute), "testName is retried at once")

		res, _ := getOne(t, r)
		assert.Equal(t, []string{"10.20.89.10"}, addrsOf(res))
	})
}

// Lookups queued on a replica that answers wait for their own answers, past
// LookupTimeout: only a replica that stops answering makes names stop waiting.
func TestQueuedLookupsWaitWhileReplicaAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		r := startResolver(t, f, replica1)

		// Names answering in 1 s each, MaxConcurrentLookups at a time: rounds
		// end at 1 s, 2 s and 3 s.
		n := 2*MaxConcurrentLookups + 4
		names := make([]string, 0, n)

		for i := range n {
			name := "name" + strconv.Itoa(i) + ".example.com"
			names = append(names, name)
			f.set(name, func(ctx context.Context, server replica) (response, error) {
				time.Sleep(time.Second)

				return answer(30*time.Second, "10.20.89.10")(ctx, server)
			})
			r.Register(name)
		}

		time.Sleep(3*time.Second - time.Millisecond)

		_, ready := r.Get(names)
		assert.False(t, ready, "the last round is still answering")

		time.Sleep(time.Millisecond)
		synctest.Wait()

		results, ready := r.Get(names)
		require.True(t, ready)

		for _, n := range names {
			assert.NotEmpty(t, results[n].IPs, n)
		}
	})
}

// A few slow names in a snapshot do not hold every lookup slot: the healthy
// names registered with them get their answers and are ready with IPs.
func TestSlowNamesDoNotBlockHealthyOnes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		r := startResolver(t, f, replica1)

		healthy := make([]string, 0, 20)

		for i := range 8 {
			name := "slow" + strconv.Itoa(i) + ".example.com"
			f.set(name, func(ctx context.Context, _ replica) (response, error) {
				<-ctx.Done()

				return response{}, ctx.Err()
			})
			r.Register(name)
		}

		for i := range 20 {
			name := "healthy" + strconv.Itoa(i) + ".example.com"
			healthy = append(healthy, name)
			f.set(name, func(ctx context.Context, server replica) (response, error) {
				time.Sleep(10 * time.Millisecond)

				return answer(30*time.Second, "10.20.89.10")(ctx, server)
			})
			r.Register(name)
		}

		time.Sleep(LookupTimeout)
		synctest.Wait()

		results, ready := r.Get(healthy)
		require.True(t, ready)

		for _, n := range healthy {
			assert.NotEmpty(t, results[n].IPs, n)
		}
	})
}

// A replica that answered, then stops answering, makes queued names stop
// waiting LookupTimeout after its last answer, not after their own lookups
// get a slot and time out.
func TestReplicaThatStopsAnsweringReleasesQueuedNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		f.set(testName, answer(30*time.Second, "10.20.89.10"))

		r := startResolver(t, f, replica1)
		r.Register(testName)
		time.Sleep(time.Second)

		// The replica stops answering. More names than slots: the last ones
		// queue until the first ones time out at 3 s.
		n := MaxConcurrentLookups + 4
		names := make([]string, 0, n)

		for i := range n {
			name := "name" + strconv.Itoa(i) + ".example.com"
			names = append(names, name)
			f.set(name, func(ctx context.Context, _ replica) (response, error) {
				<-ctx.Done()

				return response{}, ctx.Err()
			})
			r.Register(name)
		}

		time.Sleep(LookupTimeout)
		synctest.Wait()

		_, ready := r.Get(names)
		assert.True(t, ready, "ready at 3 s, not when the queued lookups time out at 5 s")
	})
}

// A replica that does not answer delays neither readiness nor the lookups on
// another replica.
func TestHangingReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDNS()
		r := startResolver(t, f, replica1, replica2)

		n := 3*MaxConcurrentLookups + 2
		names := make([]string, 0, n)

		for i := range n {
			name := "name" + strconv.Itoa(i) + ".example.com"
			names = append(names, name)
			f.set(name, func(ctx context.Context, server replica) (response, error) {
				if server == replica2 {
					<-ctx.Done()

					return response{}, ctx.Err()
				}

				return response{ips: []netip.Addr{netip.MustParseAddr("10.20.89.10")}, ttl: 30 * time.Second}, nil
			})
			r.Register(name)
		}

		// replica1 answers all names at once.
		synctest.Wait()
		assert.Equal(t, n, f.countQueries(replica1, 0))

		// replica2's queued lookups would each wait for a slot and time out,
		// 4 rounds of 2 s. It has answered nothing, so every name stops
		// waiting for it at 2 s.
		time.Sleep(LookupTimeout - time.Millisecond)

		_, ready := r.Get(names)
		assert.False(t, ready)

		time.Sleep(time.Millisecond)
		synctest.Wait()

		results, ready := r.Get(names)
		require.True(t, ready)
		assert.Equal(t, StatusOK, results[names[n-1]].Status)

		// replica1 refreshes every name on time.
		time.Sleep(29*time.Second - LookupTimeout)
		synctest.Wait()
		assert.Equal(t, n, f.countQueries(replica1, 29*time.Second))
	})
}

func TestLookupStatus(t *testing.T) {
	ip := []netip.Addr{netip.MustParseAddr("10.20.89.10")}

	assert.Equal(t, StatusOK, lookupStatus(response{ips: ip}, nil))
	assert.Equal(t, StatusNoAnswer, lookupStatus(response{ttl: time.Minute}, nil))
	assert.Equal(t, StatusDNSError, lookupStatus(response{}, errors.New("timeout")))
}

// A loop of a replica that was removed and added again answers for the old
// replica state: the new state's last answer and wake-up are not touched.
func TestStaleLoopAnswerDoesNotCountForNewReplicaState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResolver(zap.NewNop(), nil, newFakeDNS().query)
		r.Register(testName)

		st := r.names[testName]
		stale := addLoop(r, st, replica1)

		// replica1 is removed and added again.
		delete(r.replicas, replica1)
		delete(st.loops, replica1)
		addLoop(r, st, replica1)

		fresh := r.replicas[replica1]
		require.NotSame(t, stale.rs, fresh)

		answered := fresh.answered
		at := time.Now()
		resp := response{ips: []netip.Addr{netip.MustParseAddr("10.20.89.10")}, ttl: 30 * time.Second}

		assert.False(t, r.record(testName, st, replica1, stale, at, resp, StatusOK))
		assert.Equal(t, at, stale.rs.lastAnswer)
		assert.True(t, fresh.lastAnswer.IsZero())

		select {
		case <-answered:
			t.Fatal("the new replica state was woken by a stale loop")
		default:
		}

		r.Release(testName)
	})
}

// Loops that get answers at about the same time can record them in any
// order: the replica's last answer is the latest, not the last recorded.
func TestLastAnswerIsTheLatest(t *testing.T) {
	const secondName = "second.example.com"

	synctest.Test(t, func(t *testing.T) {
		r := newResolver(zap.NewNop(), nil, newFakeDNS().query)
		r.Register(testName)
		r.Register(secondName)

		l1 := addLoop(r, r.names[testName], replica1)
		l2 := addLoop(r, r.names[secondName], replica1)

		resp := response{ips: []netip.Addr{netip.MustParseAddr("10.20.89.10")}, ttl: 30 * time.Second}
		earlier := time.Now()

		time.Sleep(200 * time.Millisecond)

		latest := time.Now()

		require.True(t, r.record(testName, r.names[testName], replica1, l1, latest, resp, StatusOK))
		require.True(t, r.record(secondName, r.names[secondName], replica1, l2, earlier, resp, StatusOK))

		assert.Equal(t, latest, r.replicas[replica1].lastAnswer)

		r.Release(testName)
		r.Release(secondName)
	})
}

func TestStatusString(t *testing.T) {
	assert.Equal(t, "unknown", Status(0).String())
	assert.Equal(t, "ok", StatusOK.String())
	assert.Equal(t, "no_answer", StatusNoAnswer.String())
	assert.Equal(t, "dns_error", StatusDNSError.String())
	assert.Equal(t, "unknown", Status(42).String())
}
