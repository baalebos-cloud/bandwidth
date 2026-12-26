package main

import (
	"fmt"
	"net"
	"testing"

	"github.com/hashicorp/yamux"
)

func fakeNodes(t testing.TB, r *registry, count int, country func(int) string) []*node {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	sess, err := yamux.Server(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	nodes := make([]*node, count)
	for i := range nodes {
		nodes[i] = &node{id: fmt.Sprint("n", i), country: country(i), sess: sess}
		r.add(nodes[i])
	}
	return nodes
}

func TestPickSpreadsLoadAndUsesEveryFreeSlot(t *testing.T) {
	r := newRegistry(nil, 3)
	nodes := fakeNodes(t, r, 500, func(int) string { return "" })
	busiest := 0
	for i := 0; i < 500; i++ {
		busiest = max(busiest, r.pick("", "", nil).active)
	}
	if busiest > 2 {
		t.Errorf("one connection per node on average, but one node has %d", busiest)
	}
	// Sampling must not report "no node" while any slot is left.
	for i := 500; i < 3*len(nodes); i++ {
		if r.pick("", "", nil) == nil {
			t.Fatalf("no node after %d of %d slots", i, 3*len(nodes))
		}
	}
	if n := r.pick("", "", nil); n != nil {
		t.Fatalf("node %s is over its limit with %d", n.id, n.active)
	}
	r.done(nodes[321])
	if n := r.pick("", "", nil); n != nodes[321] {
		t.Fatalf("picked %v, want the only node with a free slot", n)
	}
}

func TestPickFindsARareCountryAndForgetsRemovedNodes(t *testing.T) {
	r := newRegistry(nil, 1000)
	nodes := fakeNodes(t, r, 500, func(i int) string {
		if i%250 == 7 {
			return "ng"
		}
		return "GH"
	})
	r.remove(nodes[7])
	for i := 0; i < 50; i++ {
		if n := r.pick("NG", "", nil); n != nodes[257] {
			t.Fatalf("picked %v, want the one connected node in NG", n)
		}
	}
	// A reconnect replaces the entry; the old tunnel's cleanup must not
	// remove the new one.
	again := &node{id: nodes[257].id, country: "NG", sess: nodes[0].sess}
	r.nodes[again.id].sess = fakeNodes(t, newRegistry(nil, 1), 1, func(int) string { return "" })[0].sess
	r.add(again)
	r.remove(nodes[257])
	if n := r.pick("ng", "", nil); n != again {
		t.Fatalf("picked %v after a reconnect, want the new tunnel", n)
	}
	r.remove(again)
	if n := r.pick("ng", "", nil); n != nil {
		t.Fatalf("picked %s, which has gone", n.id)
	}
	if len(r.online.list) != 498 || len(r.nodes) != 498 {
		t.Fatalf("%d listed, %d mapped, want 498", len(r.online.list), len(r.nodes))
	}
}

func BenchmarkPick(b *testing.B) {
	for _, count := range []int{1000, 10_000, 50_000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			r := newRegistry(nil, 100)
			fakeNodes(b, r, count, func(int) string { return "NG" })
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.done(r.pick("ng", "", nil))
			}
		})
	}
}
