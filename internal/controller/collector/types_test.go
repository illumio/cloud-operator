// Copyright 2024 Illumio, Inc. All Rights Reserved.

package collector

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/illumio/cloud-operator/api/illumio/cloud/k8sclustersync/v1"
)

func TestCreateLayer4Message(t *testing.T) {
	tests := map[string]struct {
		proto       string
		srcPort     uint32
		dstPort     uint32
		ipVersion   string
		expected    *pb.Layer4
		expectedErr error
	}{
		"TCP protocol": {
			proto:     TCP,
			srcPort:   80,
			dstPort:   8080,
			ipVersion: "",
			expected: &pb.Layer4{
				Protocol: &pb.Layer4_Tcp{
					Tcp: &pb.TCP{
						SourcePort:      80,
						DestinationPort: 8080,
						Flags:           &pb.TCPFlags{},
					},
				},
			},
			expectedErr: nil,
		},
		"UDP protocol": {
			proto:     UDP,
			srcPort:   123,
			dstPort:   456,
			ipVersion: "",
			expected: &pb.Layer4{
				Protocol: &pb.Layer4_Udp{
					Udp: &pb.UDP{
						SourcePort:      123,
						DestinationPort: 456,
					},
				},
			},
			expectedErr: nil,
		},
		"ICMP protocol with IPv4": {
			proto:     ICMP,
			srcPort:   0,
			dstPort:   0,
			ipVersion: IPv4,
			expected: &pb.Layer4{
				Protocol: &pb.Layer4_Icmpv4{
					Icmpv4: &pb.ICMPv4{},
				},
			},
			expectedErr: nil,
		},
		"ICMP protocol with IPv6": {
			proto:     ICMP,
			srcPort:   0,
			dstPort:   0,
			ipVersion: IPv6,
			expected: &pb.Layer4{
				Protocol: &pb.Layer4_Icmpv6{
					Icmpv6: &pb.ICMPv6{},
				},
			},
			expectedErr: nil,
		},
		"SCTP protocol": {
			proto:     SCTP,
			srcPort:   38412,
			dstPort:   36412,
			ipVersion: "",
			expected: &pb.Layer4{
				Protocol: &pb.Layer4_Sctp{
					Sctp: &pb.SCTP{
						SourcePort:      38412,
						DestinationPort: 36412,
					},
				},
			},
			expectedErr: nil,
		},
		"Unknown protocol": {
			proto:       "unknown",
			srcPort:     0,
			dstPort:     0,
			ipVersion:   "",
			expected:    nil,
			expectedErr: ErrIncompleteL4Flow,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result, err := CreateLayer4Message(tt.proto, tt.srcPort, tt.dstPort, tt.ipVersion)
			if tt.expectedErr != nil {
				require.ErrorIs(t, err, tt.expectedErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestCreateLayer3Message(t *testing.T) {
	tests := map[string]struct {
		source        string
		destination   string
		ipVersion     string
		expected      *pb.IP
		expectedError error
	}{
		"IPv4": {
			source:      "192.168.0.1",
			destination: "192.168.0.2",
			ipVersion:   IPv4,
			expected: &pb.IP{
				Source:      "192.168.0.1",
				Destination: "192.168.0.2",
				IpVersion:   pb.IPVersion_IP_VERSION_IPV4,
			},
			expectedError: nil,
		},
		"IPv6": {
			source:      "fe80::1",
			destination: "fe80::2",
			ipVersion:   IPv6,
			expected: &pb.IP{
				Source:      "fe80::1",
				Destination: "fe80::2",
				IpVersion:   pb.IPVersion_IP_VERSION_IPV6,
			},
			expectedError: nil,
		},
		"Unspecified IP version": {
			source:        "192.168.0.1",
			destination:   "192.168.0.2",
			ipVersion:     "unknown",
			expected:      nil,
			expectedError: ErrIncompleteL3Flow,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			result, err := CreateLayer3Message(tt.source, tt.destination, tt.ipVersion)
			if tt.expectedError != nil {
				require.ErrorIs(t, err, tt.expectedError)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}
