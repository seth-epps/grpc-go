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

// xds-resource-watch prints snapshots from named CDS and EDS subscriptions.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	clients "github.com/grpc/grpc-go-xds"
	"github.com/grpc/grpc-go-xds/grpctransport"
	"github.com/grpc/grpc-go-xds/resourcegraph"
	"github.com/grpc/grpc-go-xds/xdsclient"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	clusterpb "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	endpointpb "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	discoverypb "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
)

const (
	cdsURL = "type.googleapis.com/envoy.config.cluster.v3.Cluster"
	edsURL = "type.googleapis.com/envoy.config.endpoint.v3.ClusterLoadAssignment"
)

type resource struct{ message proto.Message }

func (r resource) Equal(other xdsclient.ResourceData) bool {
	o, ok := other.(resource)
	return ok && proto.Equal(r.message, o.message)
}

func (r resource) Bytes() []byte {
	b, _ := proto.Marshal(r.message)
	return b
}

type decoder string

func (d decoder) Decode(wire *xdsclient.AnyProto, _ xdsclient.DecodeOptions) (*xdsclient.DecodeResult, error) {
	a := wire.ToAny()
	wrapper := &discoverypb.Resource{}
	if a.MessageIs(wrapper) {
		if err := a.UnmarshalTo(wrapper); err != nil {
			return nil, err
		}
		a = wrapper.GetResource()
		if a == nil {
			return nil, errors.New("empty xDS resource wrapper")
		}
	}
	var message proto.Message
	var name string
	switch d {
	case cdsURL:
		c := &clusterpb.Cluster{}
		if err := a.UnmarshalTo(c); err != nil {
			return nil, err
		}
		name, message = c.GetName(), c
	case edsURL:
		e := &endpointpb.ClusterLoadAssignment{}
		if err := a.UnmarshalTo(e); err != nil {
			return nil, err
		}
		name, message = e.GetClusterName(), e
	default:
		return nil, fmt.Errorf("unknown type %q", d)
	}
	if _, err := xdsclient.CanonicalResourceName(name); err != nil {
		return nil, err
	}
	return &xdsclient.DecodeResult{Name: name, Resource: resource{message}}, nil
}

func dependencies(k resourcegraph.Key, data xdsclient.ResourceData) ([]resourcegraph.Key, error) {
	// This example follows only EDS clusters. Other consumers can provide
	// their own edge extractor without changing the graph or ADS client.
	c, ok := data.(resource).message.(*clusterpb.Cluster)
	if !ok || c.GetType() != clusterpb.Cluster_EDS {
		return nil, nil
	}
	name := c.GetEdsClusterConfig().GetServiceName()
	if name == "" {
		name = k.Name
	}
	return []resourcegraph.Key{{TypeURL: edsURL, Name: name}}, nil
}

func main() {
	server := flag.String("server", "localhost:18000", "xDS management server address")
	node := flag.String("node", "resource-watcher", "xDS node ID")
	kind := flag.String("type", "cds", "root resource type: cds or eds")
	name := flag.String("name", "", "exact root resource name (required)")
	plaintext := flag.Bool("insecure", false, "use plaintext for a local test server")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *server, *node, *kind, *name, *plaintext); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, server, node, kind, name string, plaintext bool) error {
	types := map[string]string{"cds": cdsURL, "eds": edsURL}
	typeURL, ok := types[kind]
	if !ok {
		return fmt.Errorf("unsupported -type %q (try cds or eds)", kind)
	}
	name, err := xdsclient.CanonicalResourceName(name)
	if err != nil {
		return err
	}
	bundle := &transportBundle{creds: credentials.NewTLS(nil)}
	var transportCredentials credentials.Bundle = bundle
	if plaintext {
		transportCredentials = insecure.NewBundle()
	}
	client, err := xdsclient.New(xdsclient.Config{
		Node: clients.Node{ID: node, UserAgentName: "xds-resource-watch"},
		Servers: []xdsclient.ServerConfig{{ServerIdentifier: clients.ServerIdentifier{
			ServerURI: server, Extensions: grpctransport.ServerIdentifierExtension{ConfigName: "default"},
		}}},
		TransportBuilder: grpctransport.NewBuilder(map[string]grpctransport.Config{"default": {Credentials: transportCredentials}}),
		ResourceTypes: map[string]xdsclient.ResourceType{
			cdsURL: {TypeURL: cdsURL, TypeName: "CDS", Decoder: decoder(cdsURL), AllResourcesRequiredInSotW: true},
			edsURL: {TypeURL: edsURL, TypeName: "EDS", Decoder: decoder(edsURL)},
		},
		Logger: slog.Default(),
	})
	if err != nil {
		return err
	}
	defer client.Close()
	graph := resourcegraph.New(client, dependencies)
	defer graph.Close()
	updates, cancel, err := graph.Subscribe(resourcegraph.Key{TypeURL: typeURL, Name: name})
	if err != nil {
		return err
	}
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return nil
		case snapshot, ok := <-updates:
			if !ok {
				return nil
			}
			printSnapshot(snapshot)
		}
	}
}

type transportBundle struct {
	creds credentials.TransportCredentials
}

func (b *transportBundle) TransportCredentials() credentials.TransportCredentials { return b.creds }
func (*transportBundle) PerRPCCredentials() credentials.PerRPCCredentials         { return nil }
func (*transportBundle) NewWithMode(mode string) (credentials.Bundle, error) {
	return nil, fmt.Errorf("unsupported credentials mode %q", mode)
}

func printSnapshot(snapshot resourcegraph.Snapshot) {
	keys := make([]resourcegraph.Key, 0, len(snapshot.Resources))
	for k := range snapshot.Resources {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b resourcegraph.Key) int {
		if c := strings.Compare(a.TypeURL, b.TypeURL); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	fmt.Printf("snapshot for %s %q\n", snapshot.Root.TypeURL, snapshot.Root.Name)
	for _, k := range keys {
		s := snapshot.Resources[k]
		fmt.Printf("  %s %q", k.TypeURL, k.Name)
		switch {
		case s.Err != nil:
			fmt.Printf(": %v\n", s.Err)
		case s.Data == nil:
			fmt.Println(": pending")
		default:
			b, err := protojson.Marshal(s.Data.(resource).message)
			if err != nil {
				fmt.Printf(": %v\n", err)
			} else {
				fmt.Printf(": %s\n", b)
			}
		}
		if s.AmbientErr != nil {
			fmt.Printf("    ambient: %v\n", s.AmbientErr)
		}
	}
}
