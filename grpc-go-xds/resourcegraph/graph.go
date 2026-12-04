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

// Package resourcegraph publishes snapshots of named xDS resources reachable
// from a root. The caller supplies the rules for extracting dependency edges.
package resourcegraph

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/grpc/grpc-go-xds/xdsclient"
)

// Key identifies a resource by type and name.
type Key struct{ TypeURL, Name string }

func (k Key) canonical() (Key, error) {
	if k.TypeURL == "" {
		return Key{}, errors.New("resourcegraph: empty resource type URL")
	}
	name, err := xdsclient.CanonicalResourceName(k.Name)
	return Key{TypeURL: k.TypeURL, Name: name}, err
}

// Source is a named watch provider, such as *xdsclient.XDSClient. Starting
// and canceling watches must not call watchers inline or wait for callbacks.
type Source interface {
	WatchResource(typeURL, name string, watcher xdsclient.ResourceWatcher) (cancel func())
}

// Dependencies extracts named children from a valid resource. A nil function
// treats every resource as a leaf. The function must return promptly and may
// be called concurrently. Data is read-only.
type Dependencies func(Key, xdsclient.ResourceData) ([]Key, error)

// State is the last known state of a resource. Nil Data and nil Err means the
// first update is pending. Ambient errors preserve Data and Children.
type State struct {
	Data       xdsclient.ResourceData
	Children   []Key
	Err        error
	AmbientErr error
}

// Snapshot is the current graph reachable from Root, including resources that
// are pending or have failed. Treat ResourceData values as read-only.
type Snapshot struct {
	Root      Key
	Resources map[Key]State
}

// Graph shares one underlying watch per reachable resource across subscribers.
// It does not own the Source. Close it before closing the Source.
type Graph struct {
	source       Source
	dependencies Dependencies
	mu           sync.Mutex
	closed       bool
	nodes        map[Key]*watch
	subs         map[*subscription]struct{}
}

type subscription struct {
	root    Key
	updates chan Snapshot
}

// New wraps source, which must not be nil.
func New(source Source, dependencies Dependencies) *Graph {
	return &Graph{source: source, dependencies: dependencies, nodes: make(map[Key]*watch), subs: make(map[*subscription]struct{})}
}

// Subscribe starts a watch rooted at any resource type. It queues an initial
// snapshot, then publishes the latest state as it changes. Slow readers may
// miss intermediate snapshots but never block xDS. Cancel closes updates and
// stops watches no longer reachable from any subscription.
func (g *Graph) Subscribe(root Key) (updates <-chan Snapshot, cancel func(), err error) {
	root, err = root.canonical()
	if err != nil {
		return nil, nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, nil, errors.New("resourcegraph: graph is closed")
	}
	s := &subscription{root: root, updates: make(chan Snapshot, 1)}
	g.subs[s] = struct{}{}
	g.reconcile()
	g.publish(s, g.reachable(root))
	return s.updates, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if _, ok := g.subs[s]; !ok {
			return
		}
		delete(g.subs, s)
		close(s.updates)
		g.reconcile()
	}, nil
}

// Close closes all subscriptions and cancels all outstanding watches.
func (g *Graph) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	for s := range g.subs {
		close(s.updates)
	}
	clear(g.subs)
	g.reconcile()
}

// reachable includes pending nodes and visits each key once, including cycles.
func (g *Graph) reachable(roots ...Key) map[Key]struct{} {
	seen := make(map[Key]struct{})
	queue := roots
	for len(queue) != 0 {
		key := queue[0]
		queue = queue[1:]
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if w := g.nodes[key]; w != nil {
			queue = append(queue, w.state.Children...)
		}
	}
	return seen
}

// reconcile runs under mu. Reachability, rather than a reference count, also
// removes orphaned cycles and keeps nodes shared by multiple roots alive.
func (g *Graph) reconcile() {
	roots := make([]Key, 0, len(g.subs))
	for s := range g.subs {
		roots = append(roots, s.root)
	}
	needed := g.reachable(roots...)
	for k := range needed {
		if g.nodes[k] == nil {
			w := &watch{graph: g, key: k}
			g.nodes[k] = w
			w.cancel = g.source.WatchResource(k.TypeURL, k.Name, w)
		}
	}
	for k, w := range g.nodes {
		if _, ok := needed[k]; !ok {
			delete(g.nodes, k)
			w.cancel()
		}
	}
}

func (g *Graph) publish(s *subscription, reachable map[Key]struct{}) {
	snapshot := Snapshot{Root: s.root, Resources: make(map[Key]State, len(reachable))}
	for k := range reachable {
		state := g.nodes[k].state
		state.Children = slices.Clone(state.Children)
		snapshot.Resources[k] = state
	}
	select {
	case <-s.updates:
	default:
	}
	s.updates <- snapshot
}

type watch struct {
	graph  *Graph
	key    Key
	cancel func()
	state  State // protected by graph.mu
}

func (w *watch) change(update func(*State), edgesChanged bool) {
	g := w.graph
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.nodes[w.key] != w {
		return
	} // queued callback for a canceled generation
	update(&w.state)
	if edgesChanged {
		g.reconcile()
	}
	for s := range g.subs {
		r := g.reachable(s.root)
		if _, ok := r[w.key]; ok {
			g.publish(s, r)
		}
	}
}

func (w *watch) ResourceChanged(data xdsclient.ResourceData, done func()) {
	defer done()
	var children []Key
	if resolve := w.graph.dependencies; resolve != nil {
		deps, err := resolve(w.key, data)
		if err == nil {
			seen := make(map[Key]bool)
			for _, dep := range deps {
				key, e := dep.canonical()
				if e != nil {
					err = e
					break
				}
				if !seen[key] {
					children = append(children, key)
					seen[key] = true
				}
			}
		}
		if err != nil {
			w.change(func(s *State) { *s = State{Err: fmt.Errorf("dependencies for %v: %w", w.key, err)} }, true)
			return
		}
	}
	w.change(func(s *State) { *s = State{Data: data, Children: children} }, true)
}

func (w *watch) ResourceError(err error, done func()) {
	defer done()
	w.change(func(s *State) { *s = State{Err: err} }, true)
}

func (w *watch) AmbientError(err error, done func()) {
	defer done()
	w.change(func(s *State) { s.AmbientErr = err }, false)
}
