// Copyright 2026 Illumio, Inc. All Rights Reserved.

package dnsresolver

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// eksPorts are the ports of the kube-dns Service on EKS and kubeadm.
func eksPorts() []discoveryv1.EndpointPort {
	return []discoveryv1.EndpointPort{
		port("metrics", corev1.ProtocolTCP, 9153),
		port("dns", corev1.ProtocolUDP, 53),
		port("dns-tcp", corev1.ProtocolTCP, 53),
	}
}

func port(name string, protocol corev1.Protocol, number int32) discoveryv1.EndpointPort {
	return discoveryv1.EndpointPort{Name: &name, Protocol: &protocol, Port: &number}
}

func endpoint(ready *bool, addrs ...string) discoveryv1.Endpoint {
	return discoveryv1.Endpoint{Addresses: addrs, Conditions: discoveryv1.EndpointConditions{Ready: ready}}
}

func endpointSlice(name string, addressType discoveryv1.AddressType, ports []discoveryv1.EndpointPort, endpoints ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: DNSNamespace,
			Labels:    map[string]string{discoveryv1.LabelServiceName: DNSServiceName},
		},
		AddressType: addressType,
		Ports:       ports,
		Endpoints:   endpoints,
	}
}

func dnsReplica(addr string) replica {
	return netip.AddrPortFrom(netip.MustParseAddr(addr), 53)
}

func TestReplicasFromSlices(t *testing.T) {
	ready, notReady := new(true), new(false)

	tests := map[string]struct {
		slices []*discoveryv1.EndpointSlice
		want   map[replica]struct{}
	}{
		"no slices": {
			want: replicaSet(),
		},
		"ready and nil ready endpoints": {
			slices: []*discoveryv1.EndpointSlice{
				endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv4, eksPorts(),
					endpoint(ready, "10.0.0.10"),
					endpoint(nil, "10.0.0.11"),
				),
			},
			want: replicaSet(dnsReplica("10.0.0.10"), dnsReplica("10.0.0.11")),
		},
		"not ready endpoints are skipped": {
			slices: []*discoveryv1.EndpointSlice{
				endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv4, eksPorts(),
					endpoint(ready, "10.0.0.10"),
					endpoint(notReady, "10.0.0.11"),
				),
			},
			want: replicaSet(dnsReplica("10.0.0.10")),
		},
		"IPv6 slices are skipped": {
			slices: []*discoveryv1.EndpointSlice{
				endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv4, eksPorts(), endpoint(ready, "10.0.0.10")),
				endpointSlice("kube-dns-b", discoveryv1.AddressTypeIPv6, eksPorts(), endpoint(ready, "fd00::10")),
			},
			want: replicaSet(dnsReplica("10.0.0.10")),
		},
		"an address in two slices is one replica": {
			slices: []*discoveryv1.EndpointSlice{
				endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv4, eksPorts(), endpoint(ready, "10.0.0.10")),
				endpointSlice("kube-dns-b", discoveryv1.AddressTypeIPv4, eksPorts(), endpoint(ready, "10.0.0.10")),
			},
			want: replicaSet(dnsReplica("10.0.0.10")),
		},
		"the port is the slice's UDP port": {
			slices: []*discoveryv1.EndpointSlice{
				endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv4,
					[]discoveryv1.EndpointPort{port("dns", corev1.ProtocolUDP, 1053)}, endpoint(ready, "10.0.0.10")),
			},
			want: replicaSet(netip.MustParseAddrPort("10.0.0.10:1053")),
		},
		"invalid addresses are skipped": {
			slices: []*discoveryv1.EndpointSlice{
				endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv4, eksPorts(), endpoint(ready, "not-an-ip", "fd00::10")),
			},
			want: replicaSet(),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, replicasFromSlices(tt.slices))
		})
	}
}

func TestDNSPort(t *testing.T) {
	tests := map[string]struct {
		ports []discoveryv1.EndpointPort
		want  uint16
	}{
		"EKS": {
			ports: eksPorts(),
			want:  53,
		},
		"no ports": {
			want: 53,
		},
		"another name, matched by protocol": {
			ports: []discoveryv1.EndpointPort{
				port("metrics", corev1.ProtocolTCP, 9153),
				port("udp-dns", corev1.ProtocolUDP, 1053),
			},
			want: 1053,
		},
		"the port named dns is preferred": {
			ports: []discoveryv1.EndpointPort{
				port("other", corev1.ProtocolUDP, 5353),
				port("dns", corev1.ProtocolUDP, 1053),
			},
			want: 1053,
		},
		"no UDP port: the metrics port is not used": {
			ports: []discoveryv1.EndpointPort{port("metrics", corev1.ProtocolTCP, 9153)},
			want:  53,
		},
		"nil protocol is TCP": {
			ports: []discoveryv1.EndpointPort{{Port: new(int32(1053))}},
			want:  53,
		},
		"nil and out-of-range ports are skipped": {
			ports: []discoveryv1.EndpointPort{
				{Protocol: new(corev1.ProtocolUDP)},
				port("dns", corev1.ProtocolUDP, 70000),
			},
			want: 53,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, dnsPort(tt.ports))
		})
	}
}

func TestSyncReplicasLogs(t *testing.T) {
	ready := new(true)

	tests := map[string]struct {
		slices  []any
		wantMsg string
	}{
		"replicas": {
			slices:  []any{endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv4, eksPorts(), endpoint(ready, "10.0.0.10"))},
			wantMsg: "CoreDNS replicas changed",
		},
		"IPv6 cluster": {
			slices:  []any{endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv6, eksPorts(), endpoint(ready, "fd00::10"))},
			wantMsg: "No IPv4 kube-dns endpoints; DNS names in policies are not resolved. IPv6 clusters are not supported",
		},
		"no slices": {
			wantMsg: "No ready kube-dns endpoints; DNS names in policies are not resolved until a CoreDNS replica is ready",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			r := newResolver(zap.New(core), nil, newFakeDNS().query)

			r.syncReplicas(tt.slices)
			require.Equal(t, 1, logs.Len())
			assert.Equal(t, tt.wantMsg, logs.All()[0].Message)

			// No change: no new log.
			r.syncReplicas(tt.slices)
			assert.Equal(t, 1, logs.Len())
		})
	}

	t.Run("no ready endpoints after replicas", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		r := newResolver(zap.New(core), nil, newFakeDNS().query)

		r.syncReplicas([]any{endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv4, eksPorts(), endpoint(ready, "10.0.0.10"))})
		r.syncReplicas([]any{endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv4, eksPorts(), endpoint(new(false), "10.0.0.10"))})

		require.Equal(t, 2, logs.Len())
		assert.Equal(t, "No ready kube-dns endpoints; DNS names in policies are not resolved until a CoreDNS replica is ready",
			logs.All()[1].Message)
	})
}

func TestWatchReplicas(t *testing.T) {
	ready := new(true)
	clientset := fake.NewClientset(
		endpointSlice("kube-dns-a", discoveryv1.AddressTypeIPv4, eksPorts(), endpoint(ready, "10.0.0.10")),
		// Another Service's slice in kube-system is ignored.
		&discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name: "metrics-server-a", Namespace: DNSNamespace,
				Labels: map[string]string{discoveryv1.LabelServiceName: "metrics-server"},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints:   []discoveryv1.Endpoint{endpoint(ready, "10.0.0.99")},
		},
	)

	r := New(zap.NewNop(), clientset)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		r.Run(ctx)
	}()

	currentReplicas := func() map[replica]struct{} {
		r.mutex.Lock()
		defer r.mutex.Unlock()

		set := make(map[replica]struct{}, len(r.replicas))
		for rep := range r.replicas {
			set[rep] = struct{}{}
		}

		return set
	}

	assert.Eventually(t, func() bool {
		return assert.ObjectsAreEqual(replicaSet(dnsReplica("10.0.0.10")), currentReplicas())
	}, 5*time.Second, 10*time.Millisecond)

	// A new replica in a second slice.
	_, err := clientset.DiscoveryV1().EndpointSlices(DNSNamespace).Create(ctx,
		endpointSlice("kube-dns-b", discoveryv1.AddressTypeIPv4, eksPorts(), endpoint(ready, "10.0.0.11")),
		metav1.CreateOptions{})
	require.NoError(t, err)

	assert.Eventually(t, func() bool {
		return assert.ObjectsAreEqual(
			replicaSet(dnsReplica("10.0.0.10"), dnsReplica("10.0.0.11")), currentReplicas())
	}, 5*time.Second, 10*time.Millisecond)

	// A deleted slice removes its replicas.
	err = clientset.DiscoveryV1().EndpointSlices(DNSNamespace).Delete(ctx, "kube-dns-a", metav1.DeleteOptions{})
	require.NoError(t, err)

	assert.Eventually(t, func() bool {
		return assert.ObjectsAreEqual(replicaSet(dnsReplica("10.0.0.11")), currentReplicas())
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
	<-done
}

func TestWatchReplicasWithNoSlices(t *testing.T) {
	// No kube-dns slice, so no event fires: the first list still makes the
	// replicas known, and a registered name is ready.
	r := New(zap.NewNop(), fake.NewClientset())
	r.Register(testName)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		r.Run(ctx)
	}()

	select {
	case <-r.Changed():
	case <-time.After(5 * time.Second):
		t.Fatal("the name did not become ready")
	}

	_, ready := r.Get([]string{testName})
	assert.True(t, ready)

	cancel()
	<-done
}

func TestWatchReplicasForbidden(t *testing.T) {
	clientset := fake.NewClientset()
	clientset.PrependReactor("list", "endpointslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(
			schema.GroupResource{Group: "discovery.k8s.io", Resource: "endpointslices"}, "", nil)
	})

	core, logs := observer.New(zap.DebugLevel)
	r := New(zap.New(core), clientset)
	r.Register(testName)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		r.Run(ctx)
	}()

	// The informer retries the list. The first failure is logged as an error,
	// the retries at debug level.
	forbidden := func() []observer.LoggedEntry {
		return logs.FilterMessage(forbiddenMsg).All()
	}

	assert.Eventually(t, func() bool { return len(forbidden()) >= 2 }, 10*time.Second, 10*time.Millisecond)

	entries := forbidden()
	assert.Equal(t, zapcore.ErrorLevel, entries[0].Level)

	for _, entry := range entries[1:] {
		assert.Equal(t, zapcore.DebugLevel, entry.Level)
	}

	// The replicas cannot be read, so the name does not wait for them.
	_, ready := r.Get([]string{testName})
	assert.True(t, ready)

	cancel()
	<-done
}
