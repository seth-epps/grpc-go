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

package resourcegraph

import (
	"errors"
	"testing"
	"time"

	"github.com/grpc/grpc-go-xds/xdsclient"
)

type fakeSource struct {
	watches map[Key]xdsclient.ResourceWatcher
	started map[Key]int
}

func (f fakeSource) WatchResource(typeURL, name string, w xdsclient.ResourceWatcher) func() {
	k := Key{typeURL, name}
	f.watches[k] = w
	f.started[k]++
	return func() { delete(f.watches, k) }
}

type children []Key

func (children) Equal(xdsclient.ResourceData) bool { return false }
func (children) Bytes() []byte                     { return nil }

func TestGraphSharedWatches(t *testing.T) {
	a, b, c, d := Key{"CDS", "a"}, Key{"CDS", "b"}, Key{"EDS", "c"}, Key{"EDS", "d"}
	f := fakeSource{map[Key]xdsclient.ResourceWatcher{}, map[Key]int{}}
	g := New(f, func(_ Key, data xdsclient.ResourceData) ([]Key, error) { return data.(children), nil })
	defer g.Close()
	subscribe := func(k Key) (<-chan Snapshot, func()) {
		t.Helper()
		ch, stop, err := g.Subscribe(k)
		if err != nil {
			t.Fatal(err)
		}
		return ch, stop
	}
	next := func(ch <-chan Snapshot, keys ...Key) Snapshot {
		t.Helper()
		select {
		case s, ok := <-ch:
			if !ok || len(s.Resources) != len(keys) {
				t.Fatalf("snapshot: %v, want keys %v", s, keys)
			}
			for _, k := range keys {
				if _, ok := s.Resources[k]; !ok {
					t.Fatalf("missing %v in snapshot %v", k, s)
				}
			}
			return s
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for snapshot")
			return Snapshot{}
		}
	}
	change := func(w xdsclient.ResourceWatcher, value children) {
		t.Helper()
		if w == nil {
			t.Fatal("missing watch")
		}
		count := 0
		w.ResourceChanged(value, func() { count++ })
		if count != 1 {
			t.Fatalf("done called %d times", count)
		}
	}
	updatesA, stopA := subscribe(a)
	next(updatesA, a)
	updatesB, stopB := subscribe(b)
	// Two roots share c. The a/b back edge must not recurse or retain watches
	// after the cycle becomes unreachable. Slow readers see the latest snapshot.
	change(f.watches[a], children{b, c, c})
	change(f.watches[b], children{a, c})
	if f.started[c] != 1 {
		t.Fatalf("shared watch started %d times", f.started[c])
	}
	change(f.watches[c], children{})
	next(updatesA, a, b, c)
	next(updatesB, a, b, c)
	updatesC, stopC := subscribe(c)
	if next(updatesC, c).Resources[c].Data == nil {
		t.Fatal("new subscriber did not see cached value")
	}
	stopC()
	stopB()
	if f.watches[b] == nil {
		t.Fatal("watch discarded while reachable from a")
	}
	// A dependency replacement removes the orphaned b/c watches.
	staleC := f.watches[c]
	change(f.watches[a], children{d})
	next(updatesA, a, d)
	if f.watches[b] != nil || f.watches[c] != nil {
		t.Fatal("orphaned watches still active")
	}
	change(f.watches[a], children{c})
	change(staleC, children{d})
	if next(updatesA, a, c).Resources[c].Data != nil {
		t.Fatal("stale callback updated a new watch")
	}
	change(f.watches[c], children{})
	err := errors.New("test error")
	f.watches[c].AmbientError(err, func() {})
	if s := next(updatesA, a, c).Resources[c]; s.Data == nil || s.AmbientErr != err {
		t.Fatalf("ambient error invalidated data: %+v", s)
	}
	f.watches[a].ResourceError(err, func() {})
	if s := next(updatesA, a).Resources[a]; s.Data != nil || s.Err != err {
		t.Fatalf("resource error retained data: %+v", s)
	}
	stopA()
	stopA()
	if _, ok := <-updatesA; ok || len(f.watches) != 0 {
		t.Fatal("cancel did not close subscription and release watches")
	}
}

func TestGraphRejectsWildcardRootsAndChildren(t *testing.T) {
	f := fakeSource{map[Key]xdsclient.ResourceWatcher{}, map[Key]int{}}
	wildcard := Key{"CDS", "*"}
	root := Key{"CDS", "root"}
	g := New(f, func(Key, xdsclient.ResourceData) ([]Key, error) { return []Key{wildcard}, nil })
	defer g.Close()
	if _, _, err := g.Subscribe(wildcard); err == nil || len(f.watches) != 0 {
		t.Fatal("wildcard root accepted")
	}
	updates, _, err := g.Subscribe(root)
	if err != nil {
		t.Fatal(err)
	}
	f.watches[root].ResourceChanged(children{}, func() {})
	if s := <-updates; s.Resources[root].Err == nil || len(f.watches) != 1 {
		t.Fatalf("wildcard edge accepted: %+v", s)
	}
	g.Close()
	if _, ok := <-updates; ok || len(f.watches) != 0 {
		t.Fatal("close did not close subscription and release watches")
	}
	if _, _, err := g.Subscribe(root); err == nil {
		t.Fatal("closed graph accepted subscription")
	}
}
