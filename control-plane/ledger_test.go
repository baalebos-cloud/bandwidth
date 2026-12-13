package main

import "testing"

func TestCreditForBytes(t *testing.T) {
	cases := []struct {
		bytes, rate uint64
		want        int64
	}{
		{0, 40000, 0},
		{1, 40000, 0}, // below one minor unit rounds down: no free minimum credit
		{bytesPerGiB, 40000, 40000},
		{10 * 1024 * 1024, 40000, 390}, // 10 MiB
		{bytesPerGiB / 2, 3, 1},
		{^uint64(0), 1 << 40, int64(^uint64(0) >> 1)}, // saturates instead of overflowing
	}
	for _, c := range cases {
		if got := creditForBytes(c.bytes, c.rate); got != c.want {
			t.Errorf("creditForBytes(%d, %d) = %d, want %d", c.bytes, c.rate, got, c.want)
		}
	}
}

func TestTransitionAllowed(t *testing.T) {
	for _, c := range []struct {
		from, to string
		ok       bool
	}{
		{"reserved", "submitted", true}, {"submitted", "success", true}, {"submitted", "needs_review", true},
		{"needs_review", "failed", true}, {"success", "failed", false}, {"failed", "success", false},
		{"reserved", "success", false}, {"needs_review", "submitted", false},
	} {
		if transitionAllowed(c.from, c.to) != c.ok {
			t.Errorf("%s -> %s: want %v", c.from, c.to, c.ok)
		}
	}
}
