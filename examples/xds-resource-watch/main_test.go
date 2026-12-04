/*
 *
 * Copyright 2026 gRPC authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/grpc/grpc-go-xds/resourcegraph"
	"github.com/grpc/grpc-go-xds/xdsclient"
	"google.golang.org/protobuf/types/known/anypb"

	clusterpb "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	discoverypb "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
)

func TestCDSDependencies(t *testing.T) {
	for _, tc := range []struct {
		name, service, want string
		wrapped             bool
	}{
		{name: "cluster-name fallback", want: "cluster"},
		{name: "wrapped resource with explicit EDS name", service: "endpoints", want: "endpoints", wrapped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &clusterpb.Cluster{Name: "cluster", ClusterDiscoveryType: &clusterpb.Cluster_Type{Type: clusterpb.Cluster_EDS}, EdsClusterConfig: &clusterpb.Cluster_EdsClusterConfig{ServiceName: tc.service}}
			wire, err := anypb.New(cluster)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wrapped {
				wire, err = anypb.New(&discoverypb.Resource{Name: cluster.GetName(), Resource: wire})
				if err != nil {
					t.Fatal(err)
				}
			}
			result, err := decoder(cdsURL).Decode(xdsclient.NewAnyProto(wire), xdsclient.DecodeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := dependencies(resourcegraph.Key{TypeURL: cdsURL, Name: result.Name}, result.Resource)
			want := []resourcegraph.Key{{TypeURL: edsURL, Name: tc.want}}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("dependencies: %v, %v; want %v", got, err, want)
			}
			if _, err := decoder(edsURL).Decode(xdsclient.NewAnyProto(wire), xdsclient.DecodeOptions{}); err == nil {
				t.Fatal("EDS decoder accepted a Cluster")
			}
		})
	}
}

func TestRunRejectsWildcard(t *testing.T) {
	if err := run(context.Background(), "unused", "test", "cds", "*", true); err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatalf("run with wildcard: %v", err)
	}
}
