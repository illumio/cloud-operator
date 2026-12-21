// Copyright 2026 Illumio, Inc. All Rights Reserved.

package dnsresolver

import (
	"context"
	"math"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
)

const (
	// DNSNamespace is the namespace of the cluster DNS Service.
	DNSNamespace = "kube-system"
	// DNSServiceName is the name of the cluster DNS Service.
	DNSServiceName = "kube-dns"

	defaultDNSPort  = 53
	dnsPortName     = "dns"
	replicaLogLimit = 10

	forbiddenMsg = "Cannot read the kube-dns EndpointSlices; DNS names in policies are not resolved. " +
		"The Helm chart grants get, list and watch on discovery.k8s.io endpointslices in kube-system through a Role"
)

// replica is the DNS address of a CoreDNS pod. CoreDNS serves UDP and TCP on
// the same port, so one address is used for both.
type replica = netip.AddrPort

// watchReplicas watches the kube-dns EndpointSlices and updates the replica
// set on every change, until ctx is done.
func (r *Resolver) watchReplicas(ctx context.Context) {
	factory := informers.NewSharedInformerFactoryWithOptions(r.clientset, 0,
		informers.WithNamespace(DNSNamespace),
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.LabelSelector = discoveryv1.LabelServiceName + "=" + DNSServiceName
		}),
	)
	informer := factory.Discovery().V1().EndpointSlices().Informer()

	// A missing permission gets a message that names it, logged as an error
	// once and then at debug level until a read succeeds: the informer retries
	// with backoff until the permission is granted. Other watch errors are
	// logged as usual.
	var forbiddenLogged atomic.Bool

	err := informer.SetWatchErrorHandlerWithContext(func(ctx context.Context, reflector *cache.Reflector, err error) {
		if apierrors.IsForbidden(err) {
			level := zapcore.ErrorLevel
			if forbiddenLogged.Swap(true) {
				level = zapcore.DebugLevel
			}

			r.logger.Log(level, forbiddenMsg, zap.Error(err))

			// Names do not wait for replicas that cannot be read.
			r.replicasUnreadable()

			return
		}

		cache.DefaultWatchErrorHandler(ctx, reflector, err)
	})
	if err != nil {
		r.logger.Error("Failed to set the EndpointSlice watch error handler", zap.Error(err))
	}

	// On any change, recompute the replicas from all the slices. The event
	// handlers and the first sync below run on different goroutines.
	var resyncMutex sync.Mutex

	// Lookup loops started from here are children of the context given to Run.
	resync := func() { //nolint:contextcheck // see above
		resyncMutex.Lock()
		defer resyncMutex.Unlock()

		// A read succeeded, so a later missing permission is logged as an
		// error again.
		forbiddenLogged.Store(false)
		r.syncReplicas(informer.GetStore().List())
	}

	_, err = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { resync() },
		UpdateFunc: func(any, any) { resync() },
		DeleteFunc: func(any) { resync() },
	})
	if err != nil {
		r.logger.Error("Failed to watch the kube-dns EndpointSlices", zap.Error(err))

		return
	}

	factory.Start(ctx.Done())

	// With no slices, no event fires, so sync once the first list is read:
	// the replicas are then known to be none.
	if cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		resync()
	}

	<-ctx.Done()
	factory.Shutdown()
}

// syncReplicas computes the replicas from the stored EndpointSlices, logs
// them if they changed, and applies them.
func (r *Resolver) syncReplicas(objs []any) {
	endpointSlices := make([]*discoveryv1.EndpointSlice, 0, len(objs))

	for _, obj := range objs {
		if s, ok := obj.(*discoveryv1.EndpointSlice); ok {
			endpointSlices = append(endpointSlices, s)
		}
	}

	replicas := replicasFromSlices(endpointSlices)
	r.logReplicas(endpointSlices, replicas)
	r.setReplicas(replicas)
}

// replicasFromSlices returns the CoreDNS replicas to query: the ready
// endpoints of the IPv4 slices. The set holds an address listed in two slices
// once, because a pod has the same port in every slice.
func replicasFromSlices(endpointSlices []*discoveryv1.EndpointSlice) map[replica]struct{} {
	replicas := make(map[replica]struct{})

	for _, s := range endpointSlices {
		if s.AddressType != discoveryv1.AddressTypeIPv4 {
			continue
		}

		port := dnsPort(s.Ports)

		for _, ep := range s.Endpoints {
			// A nil Ready means unknown and must be interpreted as ready.
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
				continue
			}

			for _, a := range ep.Addresses {
				if addr, err := netip.ParseAddr(a); err == nil && addr.Is4() {
					replicas[netip.AddrPortFrom(addr, port)] = struct{}{}
				}
			}
		}
	}

	return replicas
}

// dnsPort returns the slice's UDP port named dns, else its first UDP port,
// else 53. The kube-dns Service also has TCP ports: the same DNS port, and a
// metrics port.
func dnsPort(ports []discoveryv1.EndpointPort) uint16 {
	var first uint16

	for _, p := range ports {
		if p.Protocol == nil || *p.Protocol != corev1.ProtocolUDP || p.Port == nil ||
			*p.Port < 1 || *p.Port > math.MaxUint16 {
			continue
		}

		if p.Name != nil && *p.Name == dnsPortName {
			return uint16(*p.Port)
		}

		if first == 0 {
			first = uint16(*p.Port)
		}
	}

	if first == 0 {
		return defaultDNSPort
	}

	return first
}

// logReplicas logs the replicas, or why there are none, when that changed
// since the last log.
func (r *Resolver) logReplicas(endpointSlices []*discoveryv1.EndpointSlice, replicas map[replica]struct{}) {
	addrs := make([]string, 0, len(replicas))
	for rep := range replicas {
		addrs = append(addrs, rep.String())
	}

	slices.Sort(addrs)

	msg, level := "CoreDNS replicas changed", zapcore.InfoLevel

	switch {
	case len(replicas) > 0:
	case hasIPv6Slice(endpointSlices):
		msg, level = "No IPv4 kube-dns endpoints; DNS names in policies are not resolved. IPv6 clusters are not supported",
			zapcore.WarnLevel
	default:
		msg, level = "No ready kube-dns endpoints; DNS names in policies are not resolved until a CoreDNS replica is ready",
			zapcore.WarnLevel
	}

	logged := msg + " " + strings.Join(addrs, ",")

	r.mutex.Lock()
	unchanged := logged == r.replicaLog
	r.replicaLog = logged
	r.mutex.Unlock()

	if unchanged {
		return
	}

	r.logger.Log(level, msg,
		zap.Int("count", len(addrs)),
		zap.Strings("replicas", addrs[:min(len(addrs), replicaLogLimit)]),
	)
}

func hasIPv6Slice(endpointSlices []*discoveryv1.EndpointSlice) bool {
	return slices.ContainsFunc(endpointSlices, func(s *discoveryv1.EndpointSlice) bool {
		return s.AddressType == discoveryv1.AddressTypeIPv6
	})
}
