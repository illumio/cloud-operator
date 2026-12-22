// Copyright 2024 Illumio, Inc. All Rights Reserved.

package convert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
	v1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	pb "github.com/illumio/cloud-operator/api/illumio/cloud/k8sclustersync/v1"
)

// NewCoreResourceConverter returns a ResourceConverter for standard Kubernetes resources.
// It closes over logger to report objects whose kind-specific data cannot be
// read. Conversion reads only the given object and makes no API calls.
func NewCoreResourceConverter(logger *zap.Logger) func(ctx context.Context, obj *unstructured.Unstructured) (*pb.KubernetesObjectData, error) {
	return func(_ context.Context, obj *unstructured.Unstructured) (*pb.KubernetesObjectData, error) {
		objMeta, err := GetMetadataFromResource(logger, *obj)
		if err != nil {
			return nil, fmt.Errorf("cannot get metadata from resource: %w", err)
		}

		gvk := obj.GroupVersionKind()

		metadata := ConvertMetaObjectToMetadata(*objMeta, obj, gvk.Kind, gvk.Group, gvk.Version)

		// Enrich workload controllers with the labels applied to the pods they create.
		// These kinds have no case in ConvertMetaObjectToMetadata, so KindSpecific is
		// still nil here and safe to set.
		if workload := extractWorkloadData(obj, gvk.Kind, gvk.Group, logger); workload != nil {
			metadata.KindSpecific = &pb.KubernetesObjectData_Workload{Workload: workload}
		}

		// Enrich the provider objects that bind a load balancer to a Service. These
		// kinds also have no case in ConvertMetaObjectToMetadata. A minimal object
		// is still sent, with metadata only.
		if err := convertLoadBalancerBinding(metadata, obj, gvk.Kind, gvk.Group); err != nil {
			logger.Warn("Failed to read load balancer binding, sending metadata only",
				zap.String("kind", gvk.Kind),
				zap.String("namespace", obj.GetNamespace()),
				zap.String("name", obj.GetName()),
				zap.Error(err),
			)
		}

		// Enrich the Ingress and Gateway API objects that route traffic into the
		// cluster. Ingress, IngressClass and the Gateway API kinds have no case in
		// ConvertMetaObjectToMetadata either.
		if err := convertEntryPoint(metadata, obj, gvk.Kind, gvk.Group); err != nil {
			logger.Warn("Failed to read entry point, sending metadata only",
				zap.String("kind", gvk.Kind),
				zap.String("namespace", obj.GetNamespace()),
				zap.String("name", obj.GetName()),
				zap.Error(err),
			)
		}

		return metadata, nil
	}
}

// workloadKinds maps the controller kinds whose pod-template labels we send to
// their API group. A CRD in another group that reuses one of these kind names is
// not a workload.
var workloadKinds = map[string]string{
	"CronJob":     "batch",
	"DaemonSet":   "apps",
	"Deployment":  "apps",
	"Job":         "batch",
	"ReplicaSet":  "apps",
	"StatefulSet": "apps",
}

// extractWorkloadData reads the pod-template labels and pod selector matchLabels
// directly from the unstructured spec. It returns nil for non-workload kinds or
// when neither is present. CronJob nests the pod template one level deeper under
// spec.jobTemplate; Job and CronJob have no user-facing selector.
func extractWorkloadData(obj *unstructured.Unstructured, kind, apiGroup string, logger *zap.Logger) *pb.KubernetesWorkloadData {
	if group, ok := workloadKinds[kind]; !ok || group != apiGroup {
		return nil
	}

	specPath := []string{specField}
	if kind == "CronJob" {
		specPath = []string{specField, "jobTemplate", specField}
	}

	templateLabels, foundTemplate, err := unstructured.NestedStringMap(
		obj.Object, append(append([]string{}, specPath...), "template", "metadata", "labels")...)
	if err != nil {
		logger.Debug("Failed to read template labels", zap.String("kind", kind), zap.Error(err))
	}

	selectorLabels, foundSelector, err := unstructured.NestedStringMap(
		obj.Object, append(append([]string{}, specPath...), "selector", "matchLabels")...)
	if err != nil {
		logger.Debug("Failed to read selector matchLabels", zap.String("kind", kind), zap.Error(err))
	}

	if !foundTemplate && !foundSelector {
		return nil
	}

	data := &pb.KubernetesWorkloadData{}
	if foundTemplate {
		data.TemplateLabels = templateLabels
	}

	if foundSelector {
		data.SelectorMatchLabels = selectorLabels
	}

	return data
}

// convertObjectToMetadata extracts the ObjectMeta from a metav1.Object interface.
func convertObjectToMetadata(obj metav1.Object) metav1.ObjectMeta {
	objMetadata := metav1.ObjectMeta{
		Name:            obj.GetName(),
		Namespace:       obj.GetNamespace(),
		UID:             obj.GetUID(),
		ResourceVersion: obj.GetResourceVersion(),
		Labels:          obj.GetLabels(),
		Annotations:     obj.GetAnnotations(),
	}

	return objMetadata
}

// GetObjectMetadataFromRuntimeObject safely extracts metadata from any Kubernetes runtime.Object.
// It returns a pointer to a metav1.ObjectMeta structure if successful, along with any error encountered.
func GetObjectMetadataFromRuntimeObject(obj runtime.Object) (*metav1.ObjectMeta, error) {
	objectMeta, err := meta.Accessor(obj)
	if err != nil {
		return nil, err
	}

	convertedObjMeta := convertObjectToMetadata(objectMeta)

	return &convertedObjMeta, nil
}

// GetMetadataFromResource extracts the metav1.ObjectMeta from an unstructured.Unstructured resource.
// It utilizes the unstructured's inherent methods to access the metadata directly.
func GetMetadataFromResource(logger *zap.Logger, resource unstructured.Unstructured) (*metav1.ObjectMeta, error) {
	// Convert unstructured object to a map.
	itemMap := resource.Object
	// Extract metadata from map.
	if metadata, found := itemMap["metadata"].(map[string]any); found {
		// Convert the metadata map to JSON and then unmarshal into metav1.ObjectMeta.
		metadataJSON, err := json.Marshal(metadata)
		if err != nil {
			logger.Error("Error marshalling metadata", zap.Error(err))

			return &metav1.ObjectMeta{}, err
		}

		var objectMeta metav1.ObjectMeta
		if err := json.Unmarshal(metadataJSON, &objectMeta); err != nil {
			logger.Error("Error unmarshalling metadata", zap.Error(err))

			return &metav1.ObjectMeta{}, err
		}

		return &objectMeta, err
	} else {
		return &metav1.ObjectMeta{}, errors.New("could not grab metadata from a resource")
	}
}

// ConvertMetaObjectToMetadata takes a metav1.ObjectMeta and converts it into a proto message object KubernetesObjectData.
// rawObj is the already-listed unstructured object, used to read kind-specific data (e.g. Pod IPs) without extra API calls.
func ConvertMetaObjectToMetadata(obj metav1.ObjectMeta, rawObj *unstructured.Unstructured, kind, apiGroup, apiVersion string) *pb.KubernetesObjectData {
	ownerReferences := convertOwnerReferences(obj.GetOwnerReferences())

	objMetadata := &pb.KubernetesObjectData{
		Annotations:       obj.GetAnnotations(),
		CreationTimestamp: convertToProtoTimestamp(obj.CreationTimestamp),
		Kind:              kind,
		Labels:            obj.GetLabels(),
		Name:              obj.GetName(),
		OwnerReferences:   ownerReferences,
		ResourceVersion:   obj.GetResourceVersion(),
		Uid:               string(obj.GetUID()),
		ApiGroup:          apiGroup,
		ApiVersion:        apiVersion,
	}

	if obj.GetNamespace() != "" {
		objMetadata.Namespace = &obj.Namespace
	}

	switch kind {
	case "Pod":
		// Kind alone is not enough: CRDs in other groups can reuse core kind names
		// (e.g. serving.knative.dev Service), and must not get core data.
		if apiGroup != "" {
			return objMetadata
		}

		podIPs := extractPodIPsFromUnstructured(rawObj)

		objMetadata.KindSpecific = &pb.KubernetesObjectData_Pod{Pod: &pb.KubernetesPodData{IpAddresses: podIPs}}
	case "NetworkPolicy":
		if apiGroup != networkingv1.GroupName {
			return objMetadata
		}

		networkPolicy, err := convertToKubernetesNetworkPolicyData(rawObj)
		if err != nil {
			return objMetadata
		}

		objMetadata.KindSpecific = &pb.KubernetesObjectData_NetworkPolicy{NetworkPolicy: networkPolicy}
	case "Node":
		if apiGroup != "" {
			return objMetadata
		}

		nodeData, err := extractNodeDataFromUnstructured(rawObj)
		if err != nil {
			return objMetadata
		}

		objMetadata.KindSpecific = &pb.KubernetesObjectData_Node{Node: nodeData}
	case "Service":
		if apiGroup != "" {
			return objMetadata
		}

		convertedServiceData, err := convertToKubernetesServiceData(rawObj)
		if err != nil {
			return objMetadata
		}

		objMetadata.KindSpecific = &pb.KubernetesObjectData_Service{Service: convertedServiceData}
	}

	return objMetadata
}

// convertToKubernetesNetworkPolicyData converts an already-listed unstructured
// NetworkPolicy to KubernetesNetworkPolicyData. Reading the event's own object,
// rather than fetching the NetworkPolicy again, avoids one API call per
// NetworkPolicy, which the client's rate limit would stretch to minutes in a
// snapshot of thousands, and keeps the data on delete events.
func convertToKubernetesNetworkPolicyData(obj *unstructured.Unstructured) (*pb.KubernetesNetworkPolicyData, error) {
	if obj == nil {
		return nil, errors.New("network policy object is nil")
	}

	networkPolicy := &networkingv1.NetworkPolicy{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, networkPolicy); err != nil {
		return nil, fmt.Errorf("failed to convert unstructured to NetworkPolicy: %w", err)
	}

	return convertNetworkPolicyToProto(networkPolicy)
}

// convertNetworkPolicyToProto converts a Kubernetes NetworkPolicy to a proto message KubernetesNetworkPolicyData.
func convertNetworkPolicyToProto(networkPolicy *networkingv1.NetworkPolicy) (*pb.KubernetesNetworkPolicyData, error) {
	if networkPolicy == nil {
		return nil, errors.New("networkPolicy is nil")
	}

	var ingressRules []*pb.NetworkPolicyRule
	if len(networkPolicy.Spec.Ingress) > 0 {
		ingressRules = convertNetworkPolicyIngressRuleToProto(networkPolicy.Spec.Ingress)
	}

	var egressRules []*pb.NetworkPolicyRule
	if len(networkPolicy.Spec.Egress) > 0 {
		egressRules = convertNetworkPolicyEgressRuleToProto(networkPolicy.Spec.Egress)
	}

	var podSelector *pb.LabelSelector
	if len(networkPolicy.Spec.PodSelector.MatchLabels) > 0 || len(networkPolicy.Spec.PodSelector.MatchExpressions) > 0 {
		podSelector = convertLabelSelectorToProto(&networkPolicy.Spec.PodSelector)
	}

	var ingressEnabled, egressEnabled bool

	for _, policyType := range networkPolicy.Spec.PolicyTypes {
		switch policyType {
		case networkingv1.PolicyTypeIngress:
			ingressEnabled = true
		case networkingv1.PolicyTypeEgress:
			egressEnabled = true
		}
	}

	networkPolicyData := &pb.KubernetesNetworkPolicyData{
		PodSelector:  podSelector,
		IngressRules: ingressRules,
		EgressRules:  egressRules,
		Ingress:      ingressEnabled,
		Egress:       egressEnabled,
	}

	return networkPolicyData, nil
}

// convertLabelSelectorToProto converts a Kubernetes LabelSelector to a proto message LabelSelector.
func convertLabelSelectorToProto(podSelector *metav1.LabelSelector) *pb.LabelSelector {
	if podSelector == nil {
		return nil
	}

	return &pb.LabelSelector{
		MatchLabels:      podSelector.MatchLabels,
		MatchExpressions: convertLabelSelectorRequirementsToProto(podSelector.MatchExpressions),
	}
}

// convertLabelSelectorRequirementsToProto converts a Kubernetes LabelSelectorRequirement to a proto message LabelSelectorRequirement.
func convertLabelSelectorRequirementsToProto(requirements []metav1.LabelSelectorRequirement) []*pb.LabelSelectorRequirement {
	if len(requirements) == 0 {
		return nil
	}

	protoRequirements := make([]*pb.LabelSelectorRequirement, 0, len(requirements))
	for _, req := range requirements {
		protoRequirements = append(protoRequirements, &pb.LabelSelectorRequirement{
			Key: req.Key,
			// Operator represents a key's relationship to a set of values. Valid operators are In, NotIn, Exists and DoesNotExist.
			Operator: string(req.Operator),
			Values:   req.Values,
		})
	}

	return protoRequirements
}

// convertNetworkPolicyIngressRuleToProto converts a Kubernetes NetworkPolicyIngressRule to a proto message NetworkPolicyRule.
func convertNetworkPolicyIngressRuleToProto(ingressRules []networkingv1.NetworkPolicyIngressRule) []*pb.NetworkPolicyRule {
	if len(ingressRules) == 0 {
		return nil
	}

	protoRules := make([]*pb.NetworkPolicyRule, 0, len(ingressRules))
	for _, rule := range ingressRules {
		protoRules = append(protoRules, &pb.NetworkPolicyRule{
			Peers: convertNetworkPolicyPeerToProto(rule.From),
			Ports: convertNetworkPolicyPortToProto(rule.Ports),
		})
	}

	return protoRules
}

// convertNetworkPolicyEgressRuleToProto converts a Kubernetes NetworkPolicyEgressRule to a proto message NetworkPolicyRule.
func convertNetworkPolicyEgressRuleToProto(egressRules []networkingv1.NetworkPolicyEgressRule) []*pb.NetworkPolicyRule {
	if len(egressRules) == 0 {
		return nil
	}

	protoRules := make([]*pb.NetworkPolicyRule, 0, len(egressRules))
	for _, rule := range egressRules {
		protoRules = append(protoRules, &pb.NetworkPolicyRule{
			Peers: convertNetworkPolicyPeerToProto(rule.To),
			Ports: convertNetworkPolicyPortToProto(rule.Ports),
		})
	}

	return protoRules
}

// convertNetworkPolicyPeerToProto converts a Kubernetes NetworkPolicyPeer to a proto message Peer.
func convertNetworkPolicyPeerToProto(peers []networkingv1.NetworkPolicyPeer) []*pb.Peer {
	if len(peers) == 0 {
		return nil
	}

	protoPeers := make([]*pb.Peer, 0, len(peers))
	for _, peer := range peers {
		if peer.IPBlock != nil {
			protoPeers = append(protoPeers, &pb.Peer{
				Peer: &pb.Peer_IpBlock{IpBlock: convertIPBlockToProto(peer.IPBlock)},
			})

			continue
		}

		protoPeers = append(protoPeers, &pb.Peer{
			Peer: &pb.Peer_Pods{
				Pods: &pb.PeerSelector{
					NamespaceSelector: convertLabelSelectorToProto(peer.NamespaceSelector),
					PodSelector:       convertLabelSelectorToProto(peer.PodSelector),
				},
			},
		})
	}

	return protoPeers
}

// convertNetworkPolicyPortToProto converts a Kubernetes NetworkPolicyPort to a proto message Port.
func convertNetworkPolicyPortToProto(ports []networkingv1.NetworkPolicyPort) []*pb.Port {
	if len(ports) == 0 {
		return nil
	}

	protoPorts := make([]*pb.Port, 0, len(ports))
	for _, port := range ports {
		protoPort := &pb.Port{
			Protocol: convertProtocolToProto(port.Protocol),
		}
		if port.Port != nil {
			portString := port.Port.String()
			protoPort.Port = &portString
		}

		convertedEndPort := convertEndPortToProto(port.EndPort)
		if convertedEndPort != nil {
			protoPort.EndPort = convertedEndPort
		}

		protoPorts = append(protoPorts, protoPort)
	}

	return protoPorts
}

// convertProtocolToProto converts a Kubernetes Protocol to a proto Protocol object.
func convertProtocolToProto(protocol *v1.Protocol) pb.Port_Protocol {
	if protocol == nil {
		return pb.Port_PROTOCOL_TCP_UNSPECIFIED
	}

	switch *protocol {
	case v1.ProtocolTCP:
		return pb.Port_PROTOCOL_TCP_UNSPECIFIED
	case v1.ProtocolUDP:
		return pb.Port_PROTOCOL_UDP
	case v1.ProtocolSCTP:
		return pb.Port_PROTOCOL_SCTP
	default:
		return pb.Port_PROTOCOL_TCP_UNSPECIFIED
	}
}

// convertEndPortToProto converts a Kubernetes EndPort to a proto EndPort object.
func convertEndPortToProto(endPort *int32) *int32 {
	if endPort == nil {
		return nil
	}

	return endPort
}

// convertIPBlockToProto converts a Kubernetes IPBlock to a proto IPBlock object.
func convertIPBlockToProto(iPBlock *networkingv1.IPBlock) *pb.IPBlock {
	if iPBlock == nil {
		return nil
	}

	return &pb.IPBlock{
		Cidr:   iPBlock.CIDR,
		Except: iPBlock.Except,
	}
}

// extractNodeDataFromUnstructured reads spec.providerID and status.addresses
// from an already-listed unstructured Node. Only these two fields are read, so
// the rest of the Node (images, capacity, conditions) is not decoded. Nodes
// without a providerID (bare metal, kind, on-prem) are still returned with
// their addresses; provider_id is simply empty.
func extractNodeDataFromUnstructured(obj *unstructured.Unstructured) (*pb.KubernetesNodeData, error) {
	if obj == nil {
		return nil, errors.New("node object is nil")
	}

	providerID, _, err := unstructured.NestedString(obj.Object, "spec", "providerID")
	if err != nil {
		return nil, fmt.Errorf("failed to read spec.providerID: %w", err)
	}

	addressesField, _, err := unstructured.NestedSlice(obj.Object, "status", "addresses")
	if err != nil {
		return nil, fmt.Errorf("failed to read status.addresses: %w", err)
	}

	addresses := make([]v1.NodeAddress, 0, len(addressesField))
	for _, entry := range addressesField {
		fields, ok := entry.(map[string]any)
		if !ok {
			continue
		}

		addressType, _, _ := unstructured.NestedString(fields, "type")
		address, _, _ := unstructured.NestedString(fields, "address")
		addresses = append(addresses, v1.NodeAddress{Type: v1.NodeAddressType(addressType), Address: address})
	}

	return &pb.KubernetesNodeData{
		ProviderId:  providerID,
		IpAddresses: getNodeIpAddresses(addresses),
		Addresses:   convertNodeAddresses(addresses),
	}, nil
}

// getNodeIpAddresses returns the InternalIP and ExternalIP addresses of a node.
func getNodeIpAddresses(addresses []v1.NodeAddress) []string {
	ipAddresses := []string{}

	for _, address := range addresses {
		// We are excluding hostnames
		if address.Type == v1.NodeInternalIP || address.Type == v1.NodeExternalIP {
			ipAddresses = append(ipAddresses, address.Address)
		}
	}

	return ipAddresses
}

// convertNodeAddresses converts all of a node's status.addresses, keeping their types.
func convertNodeAddresses(addresses []v1.NodeAddress) []*pb.KubernetesNodeData_NodeAddress {
	if len(addresses) == 0 {
		return nil
	}

	result := make([]*pb.KubernetesNodeData_NodeAddress, 0, len(addresses))
	for _, address := range addresses {
		result = append(result, &pb.KubernetesNodeData_NodeAddress{
			Type:    string(address.Type),
			Address: address.Address,
		})
	}

	return result
}

// convertIngressToStringList converts an array of v1.LoadBalancerIngress to a string array.
func convertIngressToStringList(ingresses []v1.LoadBalancerIngress) []string {
	result := []string{}

	for _, ingress := range ingresses {
		if ingress.IP != "" {
			result = append(result, ingress.IP)
		}

		if ingress.Hostname != "" {
			result = append(result, ingress.Hostname)
		}
	}

	return result
}

// convertServicePortsToPorts coverts an array of v1.ServicePort objects to a proto message KubernetesServiceData_ServicePort.
func convertServicePortsToPorts(servicePorts []v1.ServicePort) []*pb.KubernetesServiceData_ServicePort {
	ports := make([]*pb.KubernetesServiceData_ServicePort, 0, len(servicePorts))
	for _, sp := range servicePorts {
		protocol := string(sp.Protocol)
		if protocol == "" {
			protocol = string(v1.ProtocolTCP)
		}

		port := &pb.KubernetesServiceData_ServicePort{
			Port:       uint32(sp.Port), //nolint:gosec
			Protocol:   protocol,
			TargetPort: sp.TargetPort.String(),
			Name:       sp.Name,
		}
		if sp.NodePort > 0 {
			port.NodePort = int32ToUint32(&sp.NodePort)
		}

		ports = append(ports, port)
	}

	return ports
}

// int32ToUint32 converts *int32 to *uint32.
func int32ToUint32(i *int32) *uint32 {
	if i == nil {
		return nil
	}

	if *i < 0 {
		panic(fmt.Sprintf("attempting to convert %d to uint32", *i))
	}

	val := uint32(*i)

	return &val
}

// Combine all IPs into a single list.
func combineIPAddresses(clusterIps []string, externalIps []string, loadBalancerIngresses []string, loadBalancerIp string) []string {
	combinedIPs := make([]string, 0, len(clusterIps)+len(externalIps)+len(loadBalancerIngresses)+1)
	combinedIPs = append(combinedIPs, clusterIps...)
	combinedIPs = append(combinedIPs, externalIps...)
	combinedIPs = append(combinedIPs, loadBalancerIngresses...)

	if loadBalancerIp != "" {
		combinedIPs = append(combinedIPs, loadBalancerIp)
	}

	return combinedIPs
}

// convertToKubernetesServiceData converts an already-listed unstructured Service
// to KubernetesServiceData. Reading the event's own object, rather than fetching
// the Service again, keeps the data on delete events and matches the event's
// resourceVersion.
func convertToKubernetesServiceData(obj *unstructured.Unstructured) (*pb.KubernetesServiceData, error) {
	if obj == nil {
		return nil, errors.New("service object is nil")
	}

	service := &v1.Service{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, service); err != nil {
		return nil, fmt.Errorf("failed to convert unstructured to Service: %w", err)
	}

	loadBalancerIngress := []string{}
	if len(service.Status.LoadBalancer.Ingress) > 0 {
		loadBalancerIngress = convertIngressToStringList(service.Status.LoadBalancer.Ingress)
	}

	ports := convertServicePortsToPorts(service.Spec.Ports)
	// Combine all IPs. Kubernetes deprecated Spec.LoadBalancerIP, but many
	// Services still set it, so we still include it in the Service's IPs.
	//lint:ignore SA1019 existing Services still set LoadBalancerIP
	combinedIPs := combineIPAddresses(service.Spec.ClusterIPs, service.Spec.ExternalIPs, loadBalancerIngress, service.Spec.LoadBalancerIP) //nolint:staticcheck // existing Services still set it

	// Convert NodePorts to ServicePorts
	servicePorts := make([]*pb.KubernetesServiceData_ServicePort, len(ports))
	for i, np := range ports {
		var nodePort *uint32

		if np.NodePort != nil {
			nodePortValue := np.GetNodePort()
			nodePort = &nodePortValue
		}

		servicePorts[i] = &pb.KubernetesServiceData_ServicePort{
			NodePort:          nodePort,
			Port:              np.GetPort(),
			Protocol:          np.GetProtocol(),
			LoadBalancerPorts: np.GetLoadBalancerPorts(),
			TargetPort:        np.GetTargetPort(),
			Name:              np.GetName(),
		}
	}

	serviceData := &pb.KubernetesServiceData{
		IpAddresses:                   combinedIPs,
		Ports:                         servicePorts,
		Type:                          string(service.Spec.Type),
		ExternalName:                  &service.Spec.ExternalName,
		LoadBalancerClass:             service.Spec.LoadBalancerClass,
		Selector:                      service.Spec.Selector,
		LoadBalancerIngress:           convertLoadBalancerIngress(service.Status.LoadBalancer.Ingress),
		LoadBalancerSourceRanges:      service.Spec.LoadBalancerSourceRanges,
		AllocateLoadBalancerNodePorts: service.Spec.AllocateLoadBalancerNodePorts,
	}

	if service.Spec.ExternalTrafficPolicy != "" {
		externalTrafficPolicy := string(service.Spec.ExternalTrafficPolicy)
		serviceData.ExternalTrafficPolicy = &externalTrafficPolicy
	}

	if service.Spec.HealthCheckNodePort > 0 {
		serviceData.HealthCheckNodePort = int32ToUint32(&service.Spec.HealthCheckNodePort)
	}

	return serviceData, nil
}

// convertLoadBalancerIngress converts a Service's status.loadBalancer.ingress
// into typed proto entries, keeping IPs and hostnames apart.
func convertLoadBalancerIngress(ingresses []v1.LoadBalancerIngress) []*pb.LoadBalancerIngress {
	if len(ingresses) == 0 {
		return nil
	}

	result := make([]*pb.LoadBalancerIngress, 0, len(ingresses))
	for _, ingress := range ingresses {
		entry := &pb.LoadBalancerIngress{}

		if ingress.IP != "" {
			entry.Ip = &ingress.IP
		}

		if ingress.Hostname != "" {
			entry.Hostname = &ingress.Hostname
		}

		if ingress.IPMode != nil {
			ipMode := string(*ingress.IPMode)
			entry.IpMode = &ipMode
		}

		for _, portStatus := range ingress.Ports {
			entry.Ports = append(entry.Ports, &pb.LoadBalancerIngress_PortStatus{
				Port:     uint32(portStatus.Port), //nolint:gosec
				Protocol: string(portStatus.Protocol),
				Error:    portStatus.Error,
			})
		}

		result = append(result, entry)
	}

	return result
}

// convertOwnerReferences converts a slice of Kubernetes OwnerReference objects into a slice of
// protobuf KubernetesOwnerReference objects.
func convertOwnerReferences(ownerReferences []metav1.OwnerReference) []*pb.KubernetesOwnerReference {
	if len(ownerReferences) == 0 {
		return nil
	}

	result := make([]*pb.KubernetesOwnerReference, 0, len(ownerReferences))
	for _, ownerRef := range ownerReferences {
		// Safely checking for nil values
		var blockOwnerDeletion bool
		if ownerRef.BlockOwnerDeletion != nil {
			blockOwnerDeletion = *ownerRef.BlockOwnerDeletion
		}

		var controller bool
		if ownerRef.Controller != nil {
			controller = *ownerRef.Controller
		}

		k8sOwnerRef := &pb.KubernetesOwnerReference{
			ApiVersion:         ownerRef.APIVersion,
			BlockOwnerDeletion: blockOwnerDeletion,
			Controller:         controller,
			Kind:               ownerRef.Kind,
			Name:               ownerRef.Name,
			Uid:                string(ownerRef.UID),
		}
		result = append(result, k8sOwnerRef)
	}

	return result
}

// extractPodIPsFromUnstructured reads the pod IP addresses from the status.podIPs
// field of an already-listed unstructured Pod object. Returns nil for a nil
// object, non-pod objects, or pods without IPs.
func extractPodIPsFromUnstructured(obj *unstructured.Unstructured) []string {
	// Only Pods carry pod IPs; guard against a nil object and against other
	// resources that happen to expose a status.podIPs field so we never treat
	// them as Pods.
	if obj == nil || obj.GetKind() != "Pod" {
		return nil
	}

	podIPsField, found, err := unstructured.NestedSlice(obj.Object, "status", "podIPs")
	if err != nil || !found {
		return nil
	}

	ips := make([]string, 0, len(podIPsField))

	for _, entry := range podIPsField {
		podIP, ok := entry.(map[string]any)
		if !ok {
			continue
		}

		if ip, ok := podIP["ip"].(string); ok && ip != "" {
			ips = append(ips, ip)
		}
	}

	return ips
}

// convertToProtoTimestamp converts a Kubernetes metav1.Time into a Protobuf Timestamp.
func convertToProtoTimestamp(k8sTime metav1.Time) *timestamppb.Timestamp {
	return timestamppb.New(k8sTime.Time)
}
