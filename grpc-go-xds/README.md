# grpc-go-xds

A standalone Go module for the generic xDS ADS and LRS clients extracted from
grpc-go. `github.com/grpc/grpc-go-xds` is the proposed upstream module path;
this checkout does not publish it.

- `xdsclient`: named v3 state-of-the-world ADS watches, federation, server
  fallback, caller-provided resource decoders, caching, and raw CSDS dumps.
- `lrsclient`: independent load reporting over LRS.
- `grpctransport`: a transport builder using public grpc-go APIs. The clients
  take a `clients.TransportBuilder` interface. Neither client directly imports
  grpc-go, although the generated Envoy service packages bring it in transitively.
- `resourcegraph`: shares watches across roots and publishes the latest
  reachable resource state. Supply your own dependency rules and consume the
  snapshots to build a resolver, picker, or another application-specific view.

## Watch a graph

Configure `xdsclient.New` with the node, server list and optional authorities,
transport builder, and decoders for the types you need. Then wrap that client:

```go
graph := resourcegraph.New(client, dependencies)
defer graph.Close() // close the graph before closing the client
updates, cancel, err := graph.Subscribe(resourcegraph.Key{
    TypeURL: "type.googleapis.com/envoy.config.cluster.v3.Cluster",
    Name:    "payments",
})
```

`dependencies` returns the named resources referenced by an update. A root
can be any configured type; subscriptions share one watch per reachable key.
Snapshots include pending resources. Resource errors invalidate the resource
and prune its outgoing edges; ambient errors leave usable data in place.
Snapshots are coalesced for slow consumers, not delivered as a lossless event
log. Empty names, `*`, and xdstp glob collections are unsupported; the client
rejects them before sending a request. This is not an inventory/listing API
and does not implement Delta xDS.

See [xds-resource-watch](../examples/xds-resource-watch) for a runnable CDS →
EDS example that also supports starting directly at EDS.

## grpc-go integration and release

grpc-go consumes this module through a local `replace` in its `go.mod`. Its
bootstrap, validation and metrics adapters stay in grpc-go. The generic
clients use the injectable `slog` logger from [PR #9598](https://github.com/grpc/grpc-go/pull/9598);
grpc-go supplies a bridge to its existing logging. The grpc-go bridge also
maps its feature flags to explicit client configuration.

`replace` directives do not propagate to downstream Go modules. To test a
downstream application against this grpc-go branch, use a workspace containing
both module directories or add local replacements for both in the downstream
application. For release, publish this module and replace the placeholder
requirement in grpc-go with a real version, removing the local `replace`.

## Coverage of issue #8313

[#8313](https://github.com/grpc/grpc-go/issues/8313) is closed and all its
listed tasks are checked. The extraction retains its in-memory configuration,
transport/credential injection, named ADS watches, federation and fallback,
custom decoding, processed and raw resource state, raw CSDS via
`DumpResources`, and load reporting. This does not change the existing gRPC
resource validation or replace gRPC's dependency manager with `resourcegraph`.

Run `go test -race ./...` in this module and
`go test ./internal/xds/... ./xds/... ./test/xds/...` from the grpc-go root.
