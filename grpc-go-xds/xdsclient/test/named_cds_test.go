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

package xdsclient_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	clients "github.com/grpc/grpc-go-xds"
	"github.com/grpc/grpc-go-xds/internal/testutils/faketransport"
	"github.com/grpc/grpc-go-xds/xdsclient"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	clusterpb "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	discoverypb "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
)

const cdsURL = "type.googleapis.com/envoy.config.cluster.v3.Cluster"

type cdsDecoder struct{}

func (cdsDecoder) Decode(a *xdsclient.AnyProto, _ xdsclient.DecodeOptions) (*xdsclient.DecodeResult, error) {
	cluster := &clusterpb.Cluster{}
	if err := a.ToAny().UnmarshalTo(cluster); err != nil {
		return nil, err
	}
	return &xdsclient.DecodeResult{Name: cluster.GetName(), Resource: cdsData{cluster}}, nil
}

type cdsData struct{ cluster *clusterpb.Cluster }

func (d cdsData) Equal(other xdsclient.ResourceData) bool {
	o, ok := other.(cdsData)
	return ok && proto.Equal(d.cluster, o.cluster)
}
func (d cdsData) Bytes() []byte { b, _ := proto.Marshal(d.cluster); return b }

type cdsWatcher struct {
	updates chan xdsclient.ResourceData
	errs    chan error
}

func (w cdsWatcher) ResourceChanged(d xdsclient.ResourceData, done func()) {
	defer done()
	w.updates <- d
}
func (w cdsWatcher) ResourceError(err error, done func()) { defer done(); w.errs <- err }
func (w cdsWatcher) AmbientError(err error, done func())  { defer done(); w.errs <- err }

type countingBuilder struct {
	clients.TransportBuilder
	calls atomic.Int32
}

func (b *countingBuilder) Build(si clients.ServerIdentifier) (clients.Transport, error) {
	b.calls.Add(1)
	return b.TransportBuilder.Build(si)
}

func TestCDSNamedOnlyAndUnexpectedResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	transport := faketransport.NewBuilder()
	builder := &countingBuilder{TransportBuilder: transport}
	client, err := xdsclient.New(xdsclient.Config{
		Node: clients.Node{ID: "test"}, TransportBuilder: builder,
		Servers:       []xdsclient.ServerConfig{{ServerIdentifier: clients.ServerIdentifier{ServerURI: "ads"}}},
		ResourceTypes: map[string]xdsclient.ResourceType{cdsURL: {TypeURL: cdsURL, TypeName: "Cluster", Decoder: cdsDecoder{}, AllResourcesRequiredInSotW: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	w := cdsWatcher{updates: make(chan xdsclient.ResourceData, 1), errs: make(chan error, 1)}
	for _, name := range []string{"", "*", "xdstp://authority/envoy.config.cluster.v3.Cluster/*", "xdstp://authority/envoy.config.cluster.v3.Cluster/collection/%2A?b=2&a=1"} {
		stop := client.WatchResource(cdsURL, name, w)
		select {
		case err := <-w.errs:
			if !strings.Contains(err.Error(), "wildcard and collection watches are unsupported") {
				t.Fatalf("watch %q: %v", name, err)
			}
		case <-ctx.Done():
			t.Fatalf("watch %q did not report an error", name)
		}
		stop()
	}
	if got := builder.calls.Load(); got != 0 {
		t.Fatalf("invalid watches built %d transports, want 0", got)
	}
	defer client.WatchResource(cdsURL, "named", w)()
	ads, err := transport.Transport(ctx, "ads")
	if err != nil {
		t.Fatal(err)
	}
	checkRequest := func(nonce string) {
		t.Helper()
		req, err := ads.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if req.GetTypeUrl() != cdsURL || !reflect.DeepEqual(req.GetResourceNames(), []string{"named"}) || req.GetResponseNonce() != nonce || req.GetErrorDetail() != nil {
			t.Fatalf("unexpected request (want named CDS with nonce %q): %s", nonce, req)
		}
	}
	checkRequest("")
	// Ignore an unsolicited type without ACK/NACK and without stalling the
	// stream's receive-side flow control before the valid CDS update.
	if err := ads.Send(ctx, &discoverypb.DiscoveryResponse{TypeUrl: "unknown", Nonce: "ignore"}); err != nil {
		t.Fatal(err)
	}
	resource, err := anypb.New(&clusterpb.Cluster{Name: "named"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ads.Send(ctx, &discoverypb.DiscoveryResponse{TypeUrl: cdsURL, Resources: []*anypb.Any{resource}, VersionInfo: "1", Nonce: "ack"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.updates:
	case err := <-w.errs:
		t.Fatalf("unexpected error: %v", err)
	case <-ctx.Done():
		t.Fatal("named CDS update stalled")
	}
	checkRequest("ack")
	quiet, cancelQuiet := context.WithTimeout(ctx, defaultTestShortTimeout)
	defer cancelQuiet()
	if req, err := ads.Recv(quiet); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected extra response: %v, %v", req, err)
	}
}
