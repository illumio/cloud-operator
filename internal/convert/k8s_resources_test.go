// Copyright 2024 Illumio, Inc. All Rights Reserved.

package convert

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	v1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	pb "github.com/illumio/cloud-operator/api/illumio/cloud/k8sclustersync/v1"
)

func (suite *ConvertTestSuite) TestConvertObjectToMetadata() {
	// Setup a mock object, e.g., a ConfigMap with predefined metadata
	configMap := metav1.ObjectMeta{
		Name:            "test-pod",
		Namespace:       "test-namespace",
		UID:             "test-uid",
		ResourceVersion: "test-version",
	}
	// Execute the function under test.
	got := ConvertMetaObjectToMetadata(configMap, nil, "configMap", "", "v1")

	// Define what you expect to get.
	want := metav1.ObjectMeta{
		Name:            "test-pod",
		Namespace:       "test-namespace",
		UID:             "test-uid",
		ResourceVersion: "test-version",
	}

	// Compare the result with the expected outcome.
	if got.GetName() != want.Name || got.GetNamespace() != want.Namespace || got.GetUid() != string(want.UID) || got.GetResourceVersion() != want.ResourceVersion {
		suite.T().Errorf("convertObjectToMetadata() = %#v, want %#v", got, want)
	}
}

func TestNewCoreResourceConverter_HappyPath(t *testing.T) {
	logger := zap.NewNop()

	converter := NewCoreResourceConverter(logger)

	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]any{
				"name":            "my-deploy",
				"namespace":       "prod",
				"uid":             "deploy-uid-123",
				"resourceVersion": "999",
				"labels": map[string]any{
					"app": "web",
				},
			},
		},
	}

	result, err := converter(context.Background(), obj)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.Equal(t, "my-deploy", result.GetName())
	assert.Equal(t, "prod", result.GetNamespace())
	assert.Equal(t, "deploy-uid-123", result.GetUid())
	assert.Equal(t, "999", result.GetResourceVersion())
	assert.Equal(t, "Deployment", result.GetKind())
	assert.Equal(t, "apps", result.GetApiGroup())
	assert.Equal(t, "v1", result.GetApiVersion())
	assert.Equal(t, "web", result.GetLabels()["app"])
}

func TestNewCoreResourceConverter_MissingMetadata(t *testing.T) {
	logger := zap.NewNop()

	converter := NewCoreResourceConverter(logger)

	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
		},
	}

	_, err := converter(context.Background(), obj)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot get metadata from resource")
}

func TestNewCoreResourceConverter_WorkloadLabels(t *testing.T) {
	// podTemplate builds a spec.template with the given pod labels.
	podTemplate := func(labels map[string]any) map[string]any {
		return map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": labels,
				},
			},
		}
	}

	tests := []struct {
		name            string
		apiVersion      string
		kind            string
		spec            map[string]any
		wantTemplate    map[string]string
		wantSelector    map[string]string
		wantWorkloadNil bool
	}{
		{
			name:       "Deployment sends template and selector labels",
			apiVersion: "apps/v1",
			kind:       "Deployment",
			spec: map[string]any{
				"selector": map[string]any{
					"matchLabels": map[string]any{"app": "web"},
				},
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{"app": "web", "tier": "frontend"},
					},
				},
			},
			wantTemplate: map[string]string{"app": "web", "tier": "frontend"},
			wantSelector: map[string]string{"app": "web"},
		},
		{
			name:       "StatefulSet sends template and selector labels",
			apiVersion: "apps/v1",
			kind:       "StatefulSet",
			spec: map[string]any{
				"selector": map[string]any{
					"matchLabels": map[string]any{"app": "db"},
				},
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{"app": "db"},
					},
				},
			},
			wantTemplate: map[string]string{"app": "db"},
			wantSelector: map[string]string{"app": "db"},
		},
		{
			name:       "DaemonSet sends template and selector labels",
			apiVersion: "apps/v1",
			kind:       "DaemonSet",
			spec: map[string]any{
				"selector": map[string]any{
					"matchLabels": map[string]any{"app": "agent"},
				},
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{"app": "agent"},
					},
				},
			},
			wantTemplate: map[string]string{"app": "agent"},
			wantSelector: map[string]string{"app": "agent"},
		},
		{
			name:       "ReplicaSet sends template and selector labels",
			apiVersion: "apps/v1",
			kind:       "ReplicaSet",
			spec: map[string]any{
				"selector": map[string]any{
					"matchLabels": map[string]any{"app": "web"},
				},
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{"app": "web"},
					},
				},
			},
			wantTemplate: map[string]string{"app": "web"},
			wantSelector: map[string]string{"app": "web"},
		},
		{
			name:         "Job sends template labels only",
			apiVersion:   "batch/v1",
			kind:         "Job",
			spec:         podTemplate(map[string]any{"job-name": "backup"}),
			wantTemplate: map[string]string{"job-name": "backup"},
			wantSelector: nil,
		},
		{
			name:       "CronJob reads template from nested jobTemplate",
			apiVersion: "batch/v1",
			kind:       "CronJob",
			spec: map[string]any{
				"jobTemplate": map[string]any{
					"spec": podTemplate(map[string]any{"app": "cron"}),
				},
			},
			wantTemplate: map[string]string{"app": "cron"},
			wantSelector: nil,
		},
		{
			name:            "Workload without template yields nil workload",
			apiVersion:      "apps/v1",
			kind:            "Deployment",
			spec:            map[string]any{},
			wantWorkloadNil: true,
		},
		{
			// Non-string label values make NestedStringMap return an error, which is
			// logged and skipped (found=false), leaving that map empty.
			name:       "Malformed label values are skipped, not fatal",
			apiVersion: "apps/v1",
			kind:       "Deployment",
			spec: map[string]any{
				"selector": map[string]any{
					"matchLabels": map[string]any{"app": int64(5)},
				},
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{"app": int64(7)},
					},
				},
			},
			wantWorkloadNil: true,
		},
		{
			// A CRD in another group that reuses a workload kind name is not a workload.
			name:       "Deployment in another API group is not a workload",
			apiVersion: "example.com/v1",
			kind:       "Deployment",
			spec: map[string]any{
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{"app": "web"},
					},
				},
			},
			wantWorkloadNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			converter := NewCoreResourceConverter(zap.NewNop())

			obj := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": tt.apiVersion,
					"kind":       tt.kind,
					"metadata": map[string]any{
						"name":      "my-workload",
						"namespace": "prod",
						"labels":    map[string]any{"top-level": "yes"},
					},
					"spec": tt.spec,
				},
			}

			result, err := converter(context.Background(), obj)
			require.NoError(t, err)
			require.NotNil(t, result)

			// Top-level labels must always survive.
			assert.Equal(t, "yes", result.GetLabels()["top-level"])

			if tt.wantWorkloadNil {
				assert.Nil(t, result.GetWorkload())

				return
			}

			workload := result.GetWorkload()
			require.NotNil(t, workload)
			assert.Equal(t, tt.wantTemplate, workload.GetTemplateLabels())
			assert.Equal(t, tt.wantSelector, workload.GetSelectorMatchLabels())
		})
	}
}

func TestNewCoreResourceConverter_NonWorkloadHasNilWorkload(t *testing.T) {
	converter := NewCoreResourceConverter(zap.NewNop())

	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "cfg",
				"namespace": "prod",
				"labels":    map[string]any{"app": "web"},
			},
		},
	}

	result, err := converter(context.Background(), obj)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.Nil(t, result.GetWorkload())
	assert.Equal(t, "web", result.GetLabels()["app"])
}

func TestGetObjectMetadataFromRuntimeObject(t *testing.T) {
	// A successful case with a valid Kubernetes object.
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "test-ns",
			Labels:    map[string]string{"app": "testing"},
		},
	}

	metaData, err := GetObjectMetadataFromRuntimeObject(pod)
	if err != nil {
		t.Errorf("Expected no error, got %v", err)
	}

	if metaData.Name != "test-pod" {
		t.Errorf("Expected Name to be 'test-pod', got '%s'", metaData.Name)
	}
}

func TestGetMetadataFromResource(t *testing.T) {
	// Create a no-op logger.
	logger := zap.NewNop()

	// Create an `unstructured.Unstructured` object with metadata.
	resource := unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "test-pod",
				"namespace": "test-namespace",
				"labels": map[string]string{
					"app": "test-app",
				},
			},
		},
	}

	// Call the function under test.
	metadata, _ := GetMetadataFromResource(logger, resource)

	// Validate the results.
	if metadata.Name != "test-pod" || metadata.Namespace != "test-namespace" || metadata.Labels["app"] != "test-app" {
		t.Errorf("Incorrect metadata extracted: %+v", metadata)
	}
}

func (suite *ConvertTestSuite) TestConvertMetaObjectToMetadata() {
	sampleData := make(map[string]string)
	creationTimestamp := metav1.Time{Time: time.Now()}

	tests := map[string]struct {
		objMeta    metav1.ObjectMeta
		kind       string
		apiGroup   string
		apiVersion string
		expected   *pb.KubernetesObjectData
	}{
		"with namespace": {
			objMeta: metav1.ObjectMeta{
				Annotations:       sampleData,
				CreationTimestamp: creationTimestamp,
				Labels:            sampleData,
				Name:              "test-name",
				Namespace:         "test-namespace",
				ResourceVersion:   "test-version",
				UID:               "test-uid",
			},
			kind:       "test-resource",
			apiGroup:   "",
			apiVersion: "v1",
			expected: &pb.KubernetesObjectData{
				Annotations:       sampleData,
				CreationTimestamp: convertToProtoTimestamp(creationTimestamp),
				Kind:              "test-resource",
				Labels:            sampleData,
				Name:              "test-name",
				Namespace:         new("test-namespace"),
				ResourceVersion:   "test-version",
				Uid:               "test-uid",
				ApiGroup:          "",
				ApiVersion:        "v1",
			},
		},
		"without namespace (cluster-scoped)": {
			objMeta: metav1.ObjectMeta{
				Annotations:       sampleData,
				CreationTimestamp: creationTimestamp,
				Labels:            sampleData,
				Name:              "test-node",
				Namespace:         "",
				ResourceVersion:   "test-version",
				UID:               "test-uid",
			},
			kind:       "Node",
			apiGroup:   "",
			apiVersion: "v1",
			expected: &pb.KubernetesObjectData{
				Annotations:       sampleData,
				CreationTimestamp: convertToProtoTimestamp(creationTimestamp),
				Kind:              "Node",
				Labels:            sampleData,
				Name:              "test-node",
				ResourceVersion:   "test-version",
				Uid:               "test-uid",
				ApiGroup:          "",
				ApiVersion:        "v1",
			},
		},
		"group resource (apps/v1)": {
			objMeta: metav1.ObjectMeta{
				Annotations:       sampleData,
				CreationTimestamp: creationTimestamp,
				Labels:            sampleData,
				Name:              "test-deploy",
				Namespace:         "test-namespace",
				ResourceVersion:   "test-version",
				UID:               "test-uid",
			},
			kind:       "Deployment",
			apiGroup:   "apps",
			apiVersion: "v1",
			expected: &pb.KubernetesObjectData{
				Annotations:       sampleData,
				CreationTimestamp: convertToProtoTimestamp(creationTimestamp),
				Kind:              "Deployment",
				Labels:            sampleData,
				Name:              "test-deploy",
				Namespace:         new("test-namespace"),
				ResourceVersion:   "test-version",
				Uid:               "test-uid",
				ApiGroup:          "apps",
				ApiVersion:        "v1",
			},
		},
		"pod with nil rawObj (no IPs)": {
			objMeta: metav1.ObjectMeta{
				Annotations:       sampleData,
				CreationTimestamp: creationTimestamp,
				Labels:            sampleData,
				Name:              "test-pod",
				Namespace:         "test-namespace",
				ResourceVersion:   "test-version",
				UID:               "test-uid",
			},
			kind:       "Pod",
			apiGroup:   "",
			apiVersion: "v1",
			expected: &pb.KubernetesObjectData{
				Annotations:       sampleData,
				CreationTimestamp: convertToProtoTimestamp(creationTimestamp),
				Kind:              "Pod",
				Labels:            sampleData,
				Name:              "test-pod",
				Namespace:         new("test-namespace"),
				ResourceVersion:   "test-version",
				Uid:               "test-uid",
				ApiGroup:          "",
				ApiVersion:        "v1",
				KindSpecific:      &pb.KubernetesObjectData_Pod{Pod: &pb.KubernetesPodData{IpAddresses: nil}},
			},
		},
	}

	for name, tt := range tests {
		suite.Run(name, func() {
			result := ConvertMetaObjectToMetadata(tt.objMeta, nil, tt.kind, tt.apiGroup, tt.apiVersion)
			suite.Equal(tt.expected, result)
		})
	}
}

func (suite *ConvertTestSuite) TestConvertOwnerReferences() {
	tests := map[string]struct {
		ownerReferences []metav1.OwnerReference
		expectedRefs    []*pb.KubernetesOwnerReference
	}{
		"empty slice": {
			ownerReferences: []metav1.OwnerReference{},
			expectedRefs:    nil,
		},
		"single OwnerReference with all fields set": {
			ownerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "v1",
					BlockOwnerDeletion: new(true),
					Controller:         new(true),
					Kind:               "Pod",
					Name:               "pod-name",
					UID:                "uid-1234",
				},
			},
			expectedRefs: []*pb.KubernetesOwnerReference{
				{
					ApiVersion:         "v1",
					BlockOwnerDeletion: true,
					Controller:         true,
					Kind:               "Pod",
					Name:               "pod-name",
					Uid:                "uid-1234",
				},
			},
		},
		"OwnerReference with nil BlockOwnerDeletion and Controller": {
			ownerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "v1",
					BlockOwnerDeletion: nil,
					Controller:         nil,
					Kind:               "Deployment",
					Name:               "deployment-name",
					UID:                "uid-5678",
				},
			},
			expectedRefs: []*pb.KubernetesOwnerReference{
				{
					ApiVersion:         "v1",
					BlockOwnerDeletion: false,
					Controller:         false,
					Kind:               "Deployment",
					Name:               "deployment-name",
					Uid:                "uid-5678",
				},
			},
		},
		"multiple OwnerReferences": {
			ownerReferences: []metav1.OwnerReference{
				{
					APIVersion:         "v1",
					BlockOwnerDeletion: new(false),
					Controller:         new(true),
					Kind:               "ReplicaSet",
					Name:               "replicaset-1",
					UID:                "uid-9999",
				},
				{
					APIVersion:         "apps/v1",
					BlockOwnerDeletion: new(true),
					Controller:         new(false),
					Kind:               "Deployment",
					Name:               "deployment-2",
					UID:                "uid-8888",
				},
			},
			expectedRefs: []*pb.KubernetesOwnerReference{
				{
					ApiVersion:         "v1",
					BlockOwnerDeletion: false,
					Controller:         true,
					Kind:               "ReplicaSet",
					Name:               "replicaset-1",
					Uid:                "uid-9999",
				},
				{
					ApiVersion:         "apps/v1",
					BlockOwnerDeletion: true,
					Controller:         false,
					Kind:               "Deployment",
					Name:               "deployment-2",
					Uid:                "uid-8888",
				},
			},
		},
	}

	for name, tt := range tests {
		suite.Run(name, func() {
			result := convertOwnerReferences(tt.ownerReferences)

			suite.Equal(tt.expectedRefs, result, "test failed: %s", name)
		})
	}
}

func TestConvertToProtoTimestamp(t *testing.T) {
	k8sTime := metav1.Time{Time: time.Now()}
	expected := timestamppb.New(k8sTime.Time)

	result := convertToProtoTimestamp(k8sTime)
	assert.Equal(t, expected, result)
}

func (suite *ConvertTestSuite) TestExtractPodIPsFromUnstructured() {
	tests := map[string]struct {
		kind        string
		status      map[string]any
		expectedIPs []string
	}{
		"single ip": {
			status:      map[string]any{"podIPs": []any{map[string]any{"ip": "10.0.0.1"}}},
			expectedIPs: []string{"10.0.0.1"},
		},
		"dual stack": {
			status: map[string]any{"podIPs": []any{
				map[string]any{"ip": "10.0.0.1"},
				map[string]any{"ip": "fd00::1"},
			}},
			expectedIPs: []string{"10.0.0.1", "fd00::1"},
		},
		"no podIPs field": {
			status:      map[string]any{},
			expectedIPs: nil,
		},
		"empty podIPs": {
			status:      map[string]any{"podIPs": []any{}},
			expectedIPs: []string{},
		},
		"entry missing ip key": {
			status:      map[string]any{"podIPs": []any{map[string]any{"foo": "bar"}}},
			expectedIPs: []string{},
		},
		// A non-Pod object that happens to carry a status.podIPs field must be
		// ignored: only Pods have pod IPs.
		"non-pod object with podIPs is ignored": {
			kind:        "Service",
			status:      map[string]any{"podIPs": []any{map[string]any{"ip": "10.0.0.1"}}},
			expectedIPs: nil,
		},
	}

	for name, tt := range tests {
		suite.Run(name, func() {
			kind := tt.kind
			if kind == "" {
				kind = "Pod"
			}

			obj := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       kind,
				"status":     tt.status,
			}}

			ips := extractPodIPsFromUnstructured(obj)
			suite.Equal(tt.expectedIPs, ips)
		})
	}
}

func (suite *ConvertTestSuite) TestConvertIngressToStringList() {
	tests := map[string]struct {
		ingress        []v1.LoadBalancerIngress
		expectedResult []string
	}{
		"both IP and Hostname": {
			ingress: []v1.LoadBalancerIngress{
				{IP: "192.168.1.1", Hostname: "something.invalid"},
			},
			expectedResult: []string{"192.168.1.1", "something.invalid"},
		},
		"only IP": {
			ingress: []v1.LoadBalancerIngress{
				{IP: "192.168.1.2"},
			},
			expectedResult: []string{"192.168.1.2"},
		},
		"only Hostname": {
			ingress: []v1.LoadBalancerIngress{
				{Hostname: "another.invalid"},
			},
			expectedResult: []string{"another.invalid"},
		},
		"empty ingress": {
			ingress:        []v1.LoadBalancerIngress{},
			expectedResult: []string{},
		},
		"nil IP and Hostname": {
			ingress: []v1.LoadBalancerIngress{
				{IP: "", Hostname: ""},
			},
			expectedResult: []string{},
		},
	}

	for name, tt := range tests {
		suite.Run(name, func() {
			result := convertIngressToStringList(tt.ingress)
			suite.Equal(tt.expectedResult, result)
		})
	}
}

func (suite *ConvertTestSuite) TestConvertServicePortsToPorts() {
	var nodePort = int32(30000)

	var nodePort2 = int32(30001)

	tests := map[string]struct {
		servicePorts   []v1.ServicePort
		expectedResult []*pb.KubernetesServiceData_ServicePort
	}{
		"single service port with node port": {
			servicePorts: []v1.ServicePort{
				{NodePort: 30000, Port: 80, Protocol: v1.ProtocolTCP},
			},
			expectedResult: []*pb.KubernetesServiceData_ServicePort{
				{NodePort: int32ToUint32(&nodePort), Port: 80, Protocol: "TCP", TargetPort: "0"},
			},
		},
		"multiple service ports with node ports": {
			servicePorts: []v1.ServicePort{
				{NodePort: 30000, Port: 80, Protocol: v1.ProtocolTCP},
				{NodePort: 30001, Port: 443, Protocol: v1.ProtocolTCP},
			},
			expectedResult: []*pb.KubernetesServiceData_ServicePort{
				{NodePort: int32ToUint32(&nodePort), Port: 80, Protocol: "TCP", TargetPort: "0"},
				{NodePort: int32ToUint32(&nodePort2), Port: 443, Protocol: "TCP", TargetPort: "0"},
			},
		},
		"service port without node port": {
			servicePorts: []v1.ServicePort{
				{NodePort: 0, Port: 80, Protocol: v1.ProtocolTCP},
			},
			expectedResult: []*pb.KubernetesServiceData_ServicePort{
				{Port: 80, Protocol: "TCP", TargetPort: "0"},
			},
		},
		"single service port without protocol": {
			servicePorts: []v1.ServicePort{
				{NodePort: 30000, Port: 80},
			},
			expectedResult: []*pb.KubernetesServiceData_ServicePort{
				{NodePort: int32ToUint32(&nodePort), Port: 80, Protocol: "TCP", TargetPort: "0"},
			},
		},
		"mix of service ports with and without node ports": {
			servicePorts: []v1.ServicePort{
				{NodePort: 30000, Port: 80, Protocol: v1.ProtocolTCP},
				{NodePort: 0, Port: 443, Protocol: v1.ProtocolTCP},
			},
			expectedResult: []*pb.KubernetesServiceData_ServicePort{
				{NodePort: int32ToUint32(&nodePort), Port: 80, Protocol: "TCP", TargetPort: "0"},
				{Port: 443, Protocol: "TCP", TargetPort: "0"},
			},
		},
		"service port with target port and name": {
			servicePorts: []v1.ServicePort{
				{Port: 80, Protocol: v1.ProtocolTCP, Name: "http", TargetPort: intstr.FromInt32(8080)},
			},
			expectedResult: []*pb.KubernetesServiceData_ServicePort{
				{Port: 80, Protocol: "TCP", TargetPort: "8080", Name: "http"},
			},
		},
		"service port with named target port": {
			servicePorts: []v1.ServicePort{
				{Port: 80, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromString("http")},
			},
			expectedResult: []*pb.KubernetesServiceData_ServicePort{
				{Port: 80, Protocol: "TCP", TargetPort: "http"},
			},
		},
		"service port with zero target port": {
			servicePorts: []v1.ServicePort{
				{Port: 80, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromInt32(0)},
			},
			expectedResult: []*pb.KubernetesServiceData_ServicePort{
				{Port: 80, Protocol: "TCP", TargetPort: "0"},
			},
		},
		"empty service ports": {
			servicePorts:   []v1.ServicePort{},
			expectedResult: []*pb.KubernetesServiceData_ServicePort{},
		},
	}

	for name, tt := range tests {
		suite.Run(name, func() {
			result := convertServicePortsToPorts(tt.servicePorts)
			suite.Equal(tt.expectedResult, result)
		})
	}
}

func (suite *ConvertTestSuite) TestCombineIPAddresses() {
	tests := map[string]struct {
		clusterIps            []string
		externalIps           []string
		loadBalancerIngresses []string
		loadBalancerIp        string
		expectedResult        []string
	}{
		"all fields populated": {
			clusterIps:            []string{"10.0.0.1", "10.0.0.2"},
			externalIps:           []string{"192.168.1.1"},
			loadBalancerIngresses: []string{"lb1.something.invalid", "lb2.something.invalid"},
			loadBalancerIp:        "34.123.45.67",
			expectedResult:        []string{"10.0.0.1", "10.0.0.2", "192.168.1.1", "lb1.something.invalid", "lb2.something.invalid", "34.123.45.67"},
		},
		"no load balancer IP": {
			clusterIps:            []string{"10.0.0.1"},
			externalIps:           []string{"192.168.1.1"},
			loadBalancerIngresses: []string{"lb1.something.invalid"},
			loadBalancerIp:        "",
			expectedResult:        []string{"10.0.0.1", "192.168.1.1", "lb1.something.invalid"},
		},
		"only cluster IPs": {
			clusterIps:            []string{"10.0.0.1", "10.0.0.2"},
			externalIps:           []string{},
			loadBalancerIngresses: []string{},
			loadBalancerIp:        "",
			expectedResult:        []string{"10.0.0.1", "10.0.0.2"},
		},
		"no IPs": {
			clusterIps:            []string{},
			externalIps:           []string{},
			loadBalancerIngresses: []string{},
			loadBalancerIp:        "",
			expectedResult:        []string{},
		},
		"mixed empty lists": {
			clusterIps:            []string{"10.0.0.1"},
			externalIps:           []string{},
			loadBalancerIngresses: []string{},
			loadBalancerIp:        "34.123.45.67",
			expectedResult:        []string{"10.0.0.1", "34.123.45.67"},
		},
	}

	for name, tt := range tests {
		suite.Run(name, func() {
			result := combineIPAddresses(tt.clusterIps, tt.externalIps, tt.loadBalancerIngresses, tt.loadBalancerIp)
			suite.Equal(tt.expectedResult, result)
		})
	}
}

func TestConvertToKubernetesServiceData(t *testing.T) {
	tests := map[string]struct {
		service        *v1.Service
		expectedResult *pb.KubernetesServiceData
		expectedError  error
	}{
		"nil service object": {
			expectedResult: nil,
			expectedError:  errors.New("service object is nil"),
		},
		"normal case, all fields populated": {
			service: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "default",
				},
				Spec: v1.ServiceSpec{
					ClusterIPs:  []string{},
					ExternalIPs: []string{"192.168.1.1"},
					//lint:ignore SA1019 existing Services still set LoadBalancerIP
					LoadBalancerIP: "34.123.45.67", //nolint:staticcheck // existing Services still set it
					Selector:       map[string]string{"app": "web"},
					Ports: []v1.ServicePort{
						{
							Name:       "port1",
							NodePort:   30001,
							Port:       8080,
							Protocol:   v1.ProtocolTCP,
							TargetPort: intstr.FromInt32(8080),
						},
						{
							Name:       "port2",
							NodePort:   30002,
							Port:       443,
							Protocol:   v1.ProtocolTCP,
							TargetPort: intstr.FromInt32(8443),
						},
					},
					Type: v1.ServiceTypeLoadBalancer,
				},
				Status: v1.ServiceStatus{
					LoadBalancer: v1.LoadBalancerStatus{
						Ingress: []v1.LoadBalancerIngress{
							{Hostname: "lb1.something.invalid"},
							{Hostname: "lb2.something.invalid"},
						},
					},
				},
			},
			expectedResult: &pb.KubernetesServiceData{
				// IpAddresses: []string{}, // Ignored in this test case
				Ports: []*pb.KubernetesServiceData_ServicePort{
					{
						NodePort:   new(uint32(30001)),
						Port:       8080,
						Protocol:   "TCP",
						TargetPort: "8080",
						Name:       "port1",
					},
					{
						NodePort:   new(uint32(30002)),
						Port:       443,
						Protocol:   "TCP",
						TargetPort: "8443",
						Name:       "port2",
					},
				},
				Type:              "LoadBalancer",
				ExternalName:      new(""),
				LoadBalancerClass: nil,
				Selector:          map[string]string{"app": "web"},
			},
			expectedError: nil,
		},
		"ClusterIP service with selector": {
			service: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "default",
				},
				Spec: v1.ServiceSpec{
					Type:     v1.ServiceTypeClusterIP,
					Selector: map[string]string{"app": "api", "tier": "backend"},
					Ports: []v1.ServicePort{
						{
							Name:       "http",
							Port:       80,
							Protocol:   v1.ProtocolTCP,
							TargetPort: intstr.FromInt32(8080),
						},
					},
				},
			},
			expectedResult: &pb.KubernetesServiceData{
				Ports: []*pb.KubernetesServiceData_ServicePort{
					{
						Port:       80,
						Protocol:   "TCP",
						TargetPort: "8080",
						Name:       "http",
					},
				},
				Type:         "ClusterIP",
				ExternalName: new(""),
				Selector:     map[string]string{"app": "api", "tier": "backend"},
			},
			expectedError: nil,
		},
		"headless service without selector": {
			service: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "default",
				},
				Spec: v1.ServiceSpec{
					Type:      v1.ServiceTypeClusterIP,
					ClusterIP: "None",
					Ports: []v1.ServicePort{
						{
							// The API server defaults targetPort to port; listed
							// objects always carry it.
							Port:       80,
							Protocol:   v1.ProtocolTCP,
							TargetPort: intstr.FromInt32(80),
						},
					},
				},
			},
			expectedResult: &pb.KubernetesServiceData{
				Ports: []*pb.KubernetesServiceData_ServicePort{
					{
						Port:       80,
						Protocol:   "TCP",
						TargetPort: "80",
					},
				},
				Type:         "ClusterIP",
				ExternalName: new(""),
			},
			expectedError: nil,
		},
		"ExternalName service": {
			service: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "default",
				},
				Spec: v1.ServiceSpec{
					Type:         v1.ServiceTypeExternalName,
					ExternalName: "my.database.example.com",
				},
			},
			expectedResult: &pb.KubernetesServiceData{
				Ports:        []*pb.KubernetesServiceData_ServicePort{},
				Type:         "ExternalName",
				ExternalName: new("my.database.example.com"),
			},
			expectedError: nil,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result, err := convertToKubernetesServiceData(serviceToUnstructured(t, tt.service))
			if tt.expectedError != nil {
				assert.EqualError(t, err, tt.expectedError.Error())
			} else {
				require.NoError(t, err)
				assertEqualKubernetesServiceData(t, tt.expectedResult, result)
			}
		})
	}
}

// serviceToUnstructured converts a typed Service to the unstructured form the
// resource watcher passes to the converter. A nil Service gives a nil object.
func serviceToUnstructured(t *testing.T, service *v1.Service) *unstructured.Unstructured {
	t.Helper()

	if service == nil {
		return nil
	}

	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(service)
	require.NoError(t, err)

	return &unstructured.Unstructured{Object: obj}
}

func assertEqualKubernetesServiceData(t *testing.T, expected, actual *pb.KubernetesServiceData) {
	t.Helper()

	assert.Equal(t, expected.GetPorts(), actual.GetPorts())
	assert.Equal(t, expected.GetType(), actual.GetType())
	assert.Equal(t, expected.GetExternalName(), actual.GetExternalName())
	assert.Equal(t, expected.GetLoadBalancerClass(), actual.GetLoadBalancerClass())
	assert.Equal(t, expected.GetSelector(), actual.GetSelector())
}

func TestConvertNetworkPolicyEgressRuleToProto(t *testing.T) {
	egressRules := []networkingv1.NetworkPolicyEgressRule{
		{
			To: []networkingv1.NetworkPolicyPeer{
				{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"team": "backend"},
					},
				},
				{
					IPBlock: &networkingv1.IPBlock{
						CIDR:   "10.0.0.0/16",
						Except: []string{"10.0.1.0/24"},
					},
				},
			},
			Ports: []networkingv1.NetworkPolicyPort{
				{
					Port: &intstr.IntOrString{IntVal: 443},
					Protocol: func() *v1.Protocol {
						proto := v1.ProtocolTCP

						return &proto
					}(),
				},
			},
		},
	}
	port := "443"

	result := convertNetworkPolicyEgressRuleToProto(egressRules)
	assert.Len(t, result, 1)
	assert.Equal(t, "backend", result[0].GetPeers()[0].GetPods().GetNamespaceSelector().GetMatchLabels()["team"])
	assert.Equal(t, "10.0.0.0/16", result[0].GetPeers()[1].GetIpBlock().GetCidr())
	assert.Equal(t, "10.0.1.0/24", result[0].GetPeers()[1].GetIpBlock().GetExcept()[0])
	assert.Equal(t, port, result[0].GetPorts()[0].GetPort())
	assert.Equal(t, pb.Port_PROTOCOL_TCP_UNSPECIFIED, result[0].GetPorts()[0].GetProtocol())
}

func TestConvertNetworkPolicyIngressRuleToProto(t *testing.T) {
	ingressRules := []networkingv1.NetworkPolicyIngressRule{
		{
			From: []networkingv1.NetworkPolicyPeer{
				{
					PodSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "frontend"},
					},
				},
				{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"team": "frontend"},
					},
				},
			},
			Ports: []networkingv1.NetworkPolicyPort{
				{
					Port: &intstr.IntOrString{IntVal: 80},
					Protocol: func() *v1.Protocol {
						proto := v1.ProtocolTCP

						return &proto
					}(),
				},
				{
					Port: &intstr.IntOrString{IntVal: 8080},
					EndPort: func() *int32 {
						endPort := int32(8090)

						return &endPort
					}(),
					Protocol: func() *v1.Protocol {
						proto := v1.ProtocolTCP

						return &proto
					}(),
				},
			},
		},
	}
	port1 := "80"
	port2 := "8080"

	result := convertNetworkPolicyIngressRuleToProto(ingressRules)
	assert.Len(t, result, 1)
	assert.Equal(t, "frontend", result[0].GetPeers()[0].GetPods().GetPodSelector().GetMatchLabels()["app"])
	assert.Equal(t, "frontend", result[0].GetPeers()[1].GetPods().GetNamespaceSelector().GetMatchLabels()["team"])
	assert.Equal(t, port1, result[0].GetPorts()[0].GetPort())
	assert.Equal(t, pb.Port_PROTOCOL_TCP_UNSPECIFIED, result[0].GetPorts()[0].GetProtocol())
	assert.Equal(t, port2, result[0].GetPorts()[1].GetPort())
	assert.Equal(t, int32(8090), result[0].GetPorts()[1].GetEndPort())
	assert.Equal(t, pb.Port_PROTOCOL_TCP_UNSPECIFIED, result[0].GetPorts()[1].GetProtocol())
}

func TestConvertNetworkPolicyPeerToProto(t *testing.T) {
	peers := []networkingv1.NetworkPolicyPeer{
		{
			IPBlock: &networkingv1.IPBlock{
				CIDR:   "192.168.0.0/16",
				Except: []string{"192.168.1.0/24"},
			},
		},
		{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"team": "backend"},
			},
		},
	}

	result := convertNetworkPolicyPeerToProto(peers)
	assert.Len(t, result, 2)
	assert.Equal(t, "192.168.0.0/16", result[0].GetIpBlock().GetCidr())
	assert.Equal(t, "192.168.1.0/24", result[0].GetIpBlock().GetExcept()[0])
	assert.Equal(t, "backend", result[1].GetPods().GetNamespaceSelector().GetMatchLabels()["team"])
}

func TestConvertNetworkPolicyNamespaceSelectorToProto(t *testing.T) {
	labelSelector := &metav1.LabelSelector{
		MatchLabels: map[string]string{"team": "dev"},
	}

	result := convertLabelSelectorToProto(labelSelector)
	assert.NotNil(t, result)
	assert.Equal(t, "dev", result.GetMatchLabels()["team"])
}

func TestConvertIPBlocksToProto(t *testing.T) {
	ipBlock := &networkingv1.IPBlock{
		CIDR:   "192.168.1.0/24",
		Except: []string{"192.168.1.1"},
	}

	result := convertIPBlockToProto(ipBlock)
	assert.NotNil(t, result)
	assert.Equal(t, "192.168.1.0/24", result.GetCidr())
	assert.Equal(t, "192.168.1.1", result.GetExcept()[0])
}

func TestConvertLabelSelectorToProto(t *testing.T) {
	podSelector := &metav1.LabelSelector{
		MatchLabels: map[string]string{"app": "test"},
	}

	result := convertLabelSelectorToProto(podSelector)
	assert.NotNil(t, result)
	assert.Equal(t, "test", result.GetMatchLabels()["app"])
}

func TestConvertNetworkPolicyToProto(t *testing.T) {
	tests := map[string]struct {
		input          *networkingv1.NetworkPolicy
		expectedPolicy *pb.KubernetesNetworkPolicyData
		expectError    bool
	}{
		"simple policy with pod selector": {
			input: &networkingv1.NetworkPolicy{
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "frontend"},
					},
					PolicyTypes: []networkingv1.PolicyType{
						networkingv1.PolicyTypeIngress,
					},
					Ingress: []networkingv1.NetworkPolicyIngressRule{
						{
							From: []networkingv1.NetworkPolicyPeer{
								{
									NamespaceSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{"team": "backend"},
									},
								},
							},
							Ports: []networkingv1.NetworkPolicyPort{},
						},
					},
				},
			},
			expectedPolicy: &pb.KubernetesNetworkPolicyData{
				Ingress: true,
				PodSelector: &pb.LabelSelector{
					MatchLabels: map[string]string{"app": "frontend"},
				},
				IngressRules: []*pb.NetworkPolicyRule{
					{
						Peers: []*pb.Peer{
							{
								Peer: &pb.Peer_Pods{
									Pods: &pb.PeerSelector{
										NamespaceSelector: &pb.LabelSelector{
											MatchLabels: map[string]string{"team": "backend"},
										},
									},
								},
							},
						},
						Ports: nil,
					},
				},
				EgressRules: nil,
			},
			expectError: false,
		},
		"complex policy with ingress and egress": {
			input: &networkingv1.NetworkPolicy{
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"role": "db"},
					},
					PolicyTypes: []networkingv1.PolicyType{
						networkingv1.PolicyTypeIngress,
						networkingv1.PolicyTypeEgress,
					},
					Ingress: []networkingv1.NetworkPolicyIngressRule{
						{
							From: []networkingv1.NetworkPolicyPeer{
								{
									PodSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{"app": "frontend"},
									},
								},
							},
							Ports: []networkingv1.NetworkPolicyPort{},
						},
					},
					Egress: []networkingv1.NetworkPolicyEgressRule{
						{
							To: []networkingv1.NetworkPolicyPeer{
								{
									IPBlock: &networkingv1.IPBlock{
										CIDR:   "10.0.0.0/16",
										Except: []string{"10.0.1.0/24"},
									},
								},
							},
							Ports: []networkingv1.NetworkPolicyPort{},
						},
					},
				},
			},
			expectedPolicy: &pb.KubernetesNetworkPolicyData{
				Ingress: true,
				Egress:  true,
				PodSelector: &pb.LabelSelector{
					MatchLabels: map[string]string{"role": "db"},
				},
				IngressRules: []*pb.NetworkPolicyRule{
					{
						Peers: []*pb.Peer{
							{
								Peer: &pb.Peer_Pods{
									Pods: &pb.PeerSelector{
										PodSelector: &pb.LabelSelector{
											MatchLabels: map[string]string{"app": "frontend"},
										},
									},
								},
							},
						},
						Ports: nil,
					},
				},
				EgressRules: []*pb.NetworkPolicyRule{
					{
						Peers: []*pb.Peer{
							{
								Peer: &pb.Peer_IpBlock{
									IpBlock: &pb.IPBlock{
										Cidr:   "10.0.0.0/16",
										Except: []string{"10.0.1.0/24"},
									},
								},
							},
						},
						Ports: nil,
					},
				},
			},
			expectError: false,
		},
		"nil policy": {
			input:          nil,
			expectedPolicy: nil,
			expectError:    true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result, err := convertNetworkPolicyToProto(tt.input)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expectedPolicy, result)
			}
		})
	}
}

func TestConvertNetworkPolicyToProto_Comprehensive(t *testing.T) {
	tests := map[string]struct {
		input          *networkingv1.NetworkPolicy
		expectedPolicy *pb.KubernetesNetworkPolicyData
		expectError    bool
	}{
		"empty policy": {
			input: &networkingv1.NetworkPolicy{
				Spec: networkingv1.NetworkPolicySpec{},
			},
			expectedPolicy: &pb.KubernetesNetworkPolicyData{
				PodSelector:  nil,
				IngressRules: nil,
				EgressRules:  nil,
			},
			expectError: false,
		},
		"policy with pod selector and ingress rule": {
			input: &networkingv1.NetworkPolicy{
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "frontend"},
					},
					Ingress: []networkingv1.NetworkPolicyIngressRule{
						{
							From: []networkingv1.NetworkPolicyPeer{
								{
									NamespaceSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{"team": "backend"},
									},
								},
							},
						},
					},
					PolicyTypes: []networkingv1.PolicyType{
						networkingv1.PolicyTypeIngress,
					},
				},
			},
			expectedPolicy: &pb.KubernetesNetworkPolicyData{
				Ingress: true,
				PodSelector: &pb.LabelSelector{
					MatchLabels: map[string]string{"app": "frontend"},
				},
				IngressRules: []*pb.NetworkPolicyRule{
					{
						Peers: []*pb.Peer{
							{
								Peer: &pb.Peer_Pods{
									Pods: &pb.PeerSelector{
										NamespaceSelector: &pb.LabelSelector{
											MatchLabels: map[string]string{"team": "backend"},
										},
									},
								},
							},
						},
					},
				},
				EgressRules: nil,
			},
			expectError: false,
		},
		"policy with egress rule and IPBlock": {
			input: &networkingv1.NetworkPolicy{
				Spec: networkingv1.NetworkPolicySpec{
					Egress: []networkingv1.NetworkPolicyEgressRule{
						{
							To: []networkingv1.NetworkPolicyPeer{
								{
									IPBlock: &networkingv1.IPBlock{
										CIDR:   "10.0.0.0/16",
										Except: []string{"10.0.1.0/24"},
									},
								},
							},
						},
					},
					PolicyTypes: []networkingv1.PolicyType{
						networkingv1.PolicyTypeEgress,
					},
				},
			},
			expectedPolicy: &pb.KubernetesNetworkPolicyData{
				PodSelector: nil,
				Ingress:     false,
				Egress:      true,
				EgressRules: []*pb.NetworkPolicyRule{
					{
						Peers: []*pb.Peer{
							{
								Peer: &pb.Peer_IpBlock{
									IpBlock: &pb.IPBlock{
										Cidr:   "10.0.0.0/16",
										Except: []string{"10.0.1.0/24"},
									},
								},
							},
						},
					},
				},
			},
			expectError: false,
		},
		"policy with mixed ingress and egress rules": {
			input: &networkingv1.NetworkPolicy{
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"role": "db"},
					},
					Ingress: []networkingv1.NetworkPolicyIngressRule{
						{
							From: []networkingv1.NetworkPolicyPeer{
								{
									PodSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{"app": "frontend"},
									},
								},
							},
						},
					},
					Egress: []networkingv1.NetworkPolicyEgressRule{
						{
							To: []networkingv1.NetworkPolicyPeer{
								{
									IPBlock: &networkingv1.IPBlock{
										CIDR:   "192.168.0.0/16",
										Except: []string{"192.168.1.0/24"},
									},
								},
							},
						},
					},
					PolicyTypes: []networkingv1.PolicyType{
						networkingv1.PolicyTypeIngress,
						networkingv1.PolicyTypeEgress,
					},
				},
			},
			expectedPolicy: &pb.KubernetesNetworkPolicyData{
				Ingress: true,
				Egress:  true,
				PodSelector: &pb.LabelSelector{
					MatchLabels: map[string]string{"role": "db"},
				},
				IngressRules: []*pb.NetworkPolicyRule{
					{
						Peers: []*pb.Peer{
							{
								Peer: &pb.Peer_Pods{
									Pods: &pb.PeerSelector{
										PodSelector: &pb.LabelSelector{
											MatchLabels: map[string]string{"app": "frontend"},
										},
									},
								},
							},
						},
					},
				},
				EgressRules: []*pb.NetworkPolicyRule{
					{
						Peers: []*pb.Peer{
							{
								Peer: &pb.Peer_IpBlock{
									IpBlock: &pb.IPBlock{
										Cidr:   "192.168.0.0/16",
										Except: []string{"192.168.1.0/24"},
									},
								},
							},
						},
					},
				},
			},
			expectError: false,
		},
		"policy with match expressions": {
			input: &networkingv1.NetworkPolicy{
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "environment",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"production", "staging"},
							},
						},
					},
				},
			},
			expectedPolicy: &pb.KubernetesNetworkPolicyData{
				PodSelector: &pb.LabelSelector{
					MatchExpressions: []*pb.LabelSelectorRequirement{
						{
							Key:      "environment",
							Operator: "In",
							Values:   []string{"production", "staging"},
						},
					},
				},
				IngressRules: nil,
				EgressRules:  nil,
			},
			expectError: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result, err := convertNetworkPolicyToProto(tt.input)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expectedPolicy, result)
			}
		})
	}
}

func TestConvertMetaObjectToMetadata_Node(t *testing.T) {
	tests := map[string]struct {
		node             *v1.Node
		apiGroup         string
		expectedNodeData *pb.KubernetesNodeData
	}{
		"node with providerID and all address types": {
			node: &v1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
				Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-0123456789"},
				Status: v1.NodeStatus{Addresses: []v1.NodeAddress{
					{Type: v1.NodeInternalIP, Address: "10.0.0.1"},
					{Type: v1.NodeExternalIP, Address: "34.1.2.3"},
					{Type: v1.NodeHostName, Address: "node-a"},
					{Type: v1.NodeInternalDNS, Address: "ip-10-0-0-1.ec2.internal"},
				}},
			},
			expectedNodeData: &pb.KubernetesNodeData{
				ProviderId:  "aws:///us-west-2a/i-0123456789",
				IpAddresses: []string{"10.0.0.1", "34.1.2.3"},
				Addresses: []*pb.KubernetesNodeData_NodeAddress{
					{Type: "InternalIP", Address: "10.0.0.1"},
					{Type: "ExternalIP", Address: "34.1.2.3"},
					{Type: "Hostname", Address: "node-a"},
					{Type: "InternalDNS", Address: "ip-10-0-0-1.ec2.internal"},
				},
			},
		},
		// Bare-metal and kind nodes have no providerID; their addresses must
		// still be sent.
		"node without providerID keeps its addresses": {
			node: &v1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "kind-worker"},
				Status: v1.NodeStatus{Addresses: []v1.NodeAddress{
					{Type: v1.NodeInternalIP, Address: "172.18.0.2"},
					{Type: v1.NodeHostName, Address: "kind-worker"},
				}},
			},
			expectedNodeData: &pb.KubernetesNodeData{
				ProviderId:  "",
				IpAddresses: []string{"172.18.0.2"},
				Addresses: []*pb.KubernetesNodeData_NodeAddress{
					{Type: "InternalIP", Address: "172.18.0.2"},
					{Type: "Hostname", Address: "kind-worker"},
				},
			},
		},
		"node without addresses": {
			node: &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}},
			expectedNodeData: &pb.KubernetesNodeData{
				IpAddresses: []string{},
			},
		},
		"openshift config Node is not parsed as a core Node": {
			node: &v1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
				Status:     v1.NodeStatus{Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: "10.0.0.1"}}},
			},
			apiGroup:         "config.openshift.io",
			expectedNodeData: nil,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(tt.node)
			require.NoError(t, err)

			result := ConvertMetaObjectToMetadata(tt.node.ObjectMeta, &unstructured.Unstructured{Object: obj}, "Node", tt.apiGroup, "v1")

			if tt.expectedNodeData == nil {
				assert.Nil(t, result.GetKindSpecific())

				return
			}

			assert.Equal(t, tt.expectedNodeData, result.GetNode())
		})
	}
}

func TestConvertMetaObjectToMetadata_NodeWithoutRawObject(t *testing.T) {
	objMeta := metav1.ObjectMeta{Name: "node-a"}

	result := ConvertMetaObjectToMetadata(objMeta, nil, "Node", "", "v1")

	assert.Nil(t, result.GetKindSpecific())
}

func TestConvertToKubernetesServiceData_LoadBalancer(t *testing.T) {
	vip := v1.LoadBalancerIPModeVIP
	proxy := v1.LoadBalancerIPModeProxy
	portError := "CertificateMismatch"

	tests := map[string]struct {
		spec     v1.ServiceSpec
		status   v1.ServiceStatus
		validate func(t *testing.T, data *pb.KubernetesServiceData)
	}{
		"AWS NLB exposes a hostname": {
			spec: v1.ServiceSpec{
				Type:                  v1.ServiceTypeLoadBalancer,
				ClusterIPs:            []string{"10.96.0.10"},
				ExternalTrafficPolicy: v1.ServiceExternalTrafficPolicyCluster,
				Ports:                 []v1.ServicePort{{Port: 80, NodePort: 30080, Protocol: v1.ProtocolTCP}},
			},
			status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{
				{Hostname: "k8s-default-web-0123.elb.us-west-2.amazonaws.com"},
			}}},
			validate: func(t *testing.T, data *pb.KubernetesServiceData) {
				t.Helper()
				assert.Equal(t, []*pb.LoadBalancerIngress{
					{Hostname: new("k8s-default-web-0123.elb.us-west-2.amazonaws.com")},
				}, data.GetLoadBalancerIngress())
				assert.Equal(t, "Cluster", data.GetExternalTrafficPolicy())
				// The hostname stays in ip_addresses for backward compatibility.
				assert.Equal(t, []string{"10.96.0.10", "k8s-default-web-0123.elb.us-west-2.amazonaws.com"}, data.GetIpAddresses())
			},
		},
		"local traffic policy with health check port and source ranges": {
			spec: v1.ServiceSpec{
				Type:                     v1.ServiceTypeLoadBalancer,
				ClusterIPs:               []string{"10.96.0.11"},
				ExternalTrafficPolicy:    v1.ServiceExternalTrafficPolicyLocal,
				HealthCheckNodePort:      32000,
				LoadBalancerSourceRanges: []string{"203.0.113.0/24", "198.51.100.7/32"},
			},
			status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{
				{IP: "34.120.1.2", IPMode: &vip},
			}}},
			validate: func(t *testing.T, data *pb.KubernetesServiceData) {
				t.Helper()
				assert.Equal(t, "Local", data.GetExternalTrafficPolicy())
				assert.Equal(t, uint32(32000), data.GetHealthCheckNodePort())
				assert.Equal(t, []string{"203.0.113.0/24", "198.51.100.7/32"}, data.GetLoadBalancerSourceRanges())
				assert.Equal(t, []*pb.LoadBalancerIngress{
					{Ip: new("34.120.1.2"), IpMode: new("VIP")},
				}, data.GetLoadBalancerIngress())
			},
		},
		"IP and hostname with port status": {
			spec: v1.ServiceSpec{
				Type:                          v1.ServiceTypeLoadBalancer,
				AllocateLoadBalancerNodePorts: new(false),
			},
			status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{
				{
					IP:       "192.0.2.10",
					Hostname: "lb.example.com",
					IPMode:   &proxy,
					Ports: []v1.PortStatus{
						{Port: 80, Protocol: v1.ProtocolTCP},
						{Port: 443, Protocol: v1.ProtocolTCP, Error: &portError},
					},
				},
			}}},
			validate: func(t *testing.T, data *pb.KubernetesServiceData) {
				t.Helper()
				assert.False(t, data.GetAllocateLoadBalancerNodePorts())
				require.NotNil(t, data.AllocateLoadBalancerNodePorts)
				assert.Equal(t, []*pb.LoadBalancerIngress{{
					Ip:       new("192.0.2.10"),
					Hostname: new("lb.example.com"),
					IpMode:   new("Proxy"),
					Ports: []*pb.LoadBalancerIngress_PortStatus{
						{Port: 80, Protocol: "TCP"},
						{Port: 443, Protocol: "TCP", Error: new("CertificateMismatch")},
					},
				}}, data.GetLoadBalancerIngress())
			},
		},
		"ClusterIP service has no load balancer fields": {
			spec: v1.ServiceSpec{
				Type:       v1.ServiceTypeClusterIP,
				ClusterIPs: []string{"10.96.0.12"},
			},
			validate: func(t *testing.T, data *pb.KubernetesServiceData) {
				t.Helper()
				assert.Empty(t, data.GetLoadBalancerIngress())
				assert.Nil(t, data.ExternalTrafficPolicy)
				assert.Nil(t, data.HealthCheckNodePort)
				assert.Empty(t, data.GetLoadBalancerSourceRanges())
				assert.Nil(t, data.AllocateLoadBalancerNodePorts)
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := convertToKubernetesServiceData(serviceToUnstructured(t, &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
				Spec:       tt.spec,
				Status:     tt.status,
			}))
			require.NoError(t, err)

			tt.validate(t, data)
		})
	}
}

// A delete event carries the deleted object, which no longer exists in the API.
// The Service data must come from that object, not from a fresh GET.
func TestConvertMetaObjectToMetadata_DeletedServiceKeepsData(t *testing.T) {
	service := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: v1.ServiceSpec{
			Type:                  v1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: v1.ServiceExternalTrafficPolicyLocal,
		},
		Status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{
			{IP: "34.120.1.2"},
		}}},
	}

	result := ConvertMetaObjectToMetadata(service.ObjectMeta, serviceToUnstructured(t, service), "Service", "", "v1")

	require.NotNil(t, result.GetService())
	assert.Equal(t, "Local", result.GetService().GetExternalTrafficPolicy())
	assert.Equal(t, []*pb.LoadBalancerIngress{{Ip: new("34.120.1.2")}}, result.GetService().GetLoadBalancerIngress())
}

// The NetworkPolicy data must come from the listed or watched object, not from a
// GET per NetworkPolicy: a snapshot of thousands of NetworkPolicies would be
// throttled by the client's rate limit, and a delete event carries an object
// that no longer exists in the API.
func TestConvertMetaObjectToMetadata_NetworkPolicyReadFromObject(t *testing.T) {
	tcp := v1.ProtocolTCP
	port := intstr.FromInt32(8080)
	networkPolicy := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "allow-web", Namespace: "default"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From:  []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "client"}}}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}},
			}},
		},
	}

	expected, err := convertNetworkPolicyToProto(networkPolicy)
	require.NoError(t, err)

	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(networkPolicy)
	require.NoError(t, err)

	result := ConvertMetaObjectToMetadata(networkPolicy.ObjectMeta, &unstructured.Unstructured{Object: obj}, "NetworkPolicy", networkingv1.GroupName, "v1")

	require.NotNil(t, result.GetNetworkPolicy())
	assert.True(t, proto.Equal(expected, result.GetNetworkPolicy()), "got %v, want %v", result.GetNetworkPolicy(), expected)
}

// A NetworkPolicy without its object is sent with metadata only.
func TestConvertMetaObjectToMetadata_NetworkPolicyWithoutObject(t *testing.T) {
	objMeta := metav1.ObjectMeta{Name: "allow-web", Namespace: "default"}
	result := ConvertMetaObjectToMetadata(objMeta, nil, "NetworkPolicy", networkingv1.GroupName, "v1")

	assert.Equal(t, "allow-web", result.GetName())
	assert.Nil(t, result.GetKindSpecific())
}

// CRDs in other groups can reuse core kind names. They must be sent with
// metadata only, never with data read from a core object of the same name.
func TestConvertMetaObjectToMetadata_OtherGroupKindsGetMetadataOnly(t *testing.T) {
	objMeta := metav1.ObjectMeta{Name: "web", Namespace: "default"}
	coreService := &v1.Service{
		ObjectMeta: objMeta,
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, ClusterIPs: []string{"10.96.0.10"}},
	}

	tests := map[string]struct {
		kind     string
		apiGroup string
	}{
		"knative Service":       {kind: "Service", apiGroup: "serving.knative.dev"},
		"calico NetworkPolicy":  {kind: "NetworkPolicy", apiGroup: "crd.projectcalico.org"},
		"non-core Pod":          {kind: "Pod", apiGroup: "example.com"},
		"openshift config Node": {kind: "Node", apiGroup: "config.openshift.io"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			obj := serviceToUnstructured(t, coreService)
			obj.SetKind(tt.kind)
			obj.SetAPIVersion(tt.apiGroup + "/v1")

			result := ConvertMetaObjectToMetadata(objMeta, obj, tt.kind, tt.apiGroup, "v1")

			assert.Equal(t, "web", result.GetName())
			assert.Nil(t, result.GetKindSpecific())
		})
	}
}
