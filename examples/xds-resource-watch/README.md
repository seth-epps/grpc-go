# Named CDS / EDS test client

This example is a separate Go module. It uses the extracted client and prints
resource graph snapshots to stdout. The original sandbox is not needed.

```sh
go run . -insecure -server localhost:18000 -node test-node -type cds -name my-cluster
go run . -insecure -server localhost:18000 -node test-node -type eds -name my-endpoints
```

Use `-insecure` only for a plaintext test server. With a CDS root, the example
starts an EDS watch for the cluster's configured service name (or the cluster
name as a fallback), and removes the old watch if that reference changes.
This example takes named roots from the default authority and does not read a
gRPC bootstrap file. Use exact names: `-name '*'` fails immediately.

If you move this directory, update the `replace` in `go.mod` to point to your
copy of `grpc-go-xds`. No local grpc-go checkout is required to run this example.
