package main

import (
	"bytes"
	"io"
	"net"
	"testing"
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
