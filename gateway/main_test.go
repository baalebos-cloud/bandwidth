package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadLenPrefixed(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{0, 5})
	buf.WriteString("hello")
	got, err := readLenPrefixed(&buf)
	if err != nil || got != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestReadLenPrefixedTruncated(t *testing.T) {
	if _, err := readLenPrefixed(bytes.NewReader([]byte{0, 9, 'a'})); err == nil {
		t.Fatal("truncated frame was accepted")
	}
}

func TestCountingConnCountsEveryByteRead(t *testing.T) {
	client, server := net.Pipe()
	payload := bytes.Repeat([]byte{0xAB}, 100_000)
	go func() { client.Write(payload); client.Close() }()
	cc := &countingConn{Conn: server}
	n, err := io.Copy(io.Discard, cc)
	if err != nil {
		t.Fatal(err)
	}
	if uint64(n) != cc.bytesRead.Load() || n != int64(len(payload)) {
		t.Fatalf("copied %d, counted %d, sent %d", n, cc.bytesRead.Load(), len(payload))
	}
}

func TestFinalizeRetriesTransientFailures(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	*controlPlaneURL = srv.URL
	if !finalizeSessionWithControlPlane("s1", 42) || calls.Load() != 3 {
		t.Fatalf("want success after 3 calls, got %d calls", calls.Load())
	}
}

func TestFinalizeTreatsConflictAsDoneAndDoesNotRetry4xx(t *testing.T) {
	for status, want := range map[int]bool{http.StatusConflict: true, http.StatusNotFound: false} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(status)
		}))
		*controlPlaneURL = srv.URL
		if got := finalizeSessionWithControlPlane("s1", 42); got != want || calls.Load() != 1 {
			t.Errorf("status %d: got %v after %d calls, want %v after 1", status, got, calls.Load(), want)
		}
		srv.Close()
	}
}

func TestReadLenPrefixedRejectsOversizedField(t *testing.T) {
	big := make([]byte, 2+maxFieldLen+1)
	big[0], big[1] = byte((maxFieldLen+1)>>8), byte((maxFieldLen+1)&0xff)
	if _, err := readLenPrefixed(bytes.NewReader(big)); err == nil {
		t.Fatal("oversized handshake field accepted")
	}
	if _, err := readLenPrefixed(bytes.NewReader([]byte{0, 0})); err == nil {
		t.Fatal("empty handshake field accepted")
	}
}

func TestRelayStopsAtByteCap(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	go func() {
		chunk := make([]byte, 4096)
		for i := 0; i < 10; i++ {
			if _, err := client.Write(chunk); err != nil {
				return
			}
		}
		client.Close()
	}()
	n, reason := relayUntilDone(server, time.Second, 10000)
	if n != 10000 || reason != "session byte cap reached" {
		t.Fatalf("got %d bytes (%s), want exactly 10000 at the cap", n, reason)
	}
}

func TestRelayEndsOnIdleTimeout(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go client.Write([]byte("hello"))
	start := time.Now()
	n, reason := relayUntilDone(server, 100*time.Millisecond, 1<<20)
	if n != 5 || reason != "idle timeout" || time.Since(start) > 2*time.Second {
		t.Fatalf("got %d bytes (%s) after %v", n, reason, time.Since(start))
	}
}
