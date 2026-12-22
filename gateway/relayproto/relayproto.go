// Package relayproto is the wire protocol between the gateway and a node.
//
// A node keeps one TLS 1.3 connection open to the gateway and runs yamux
// over it, with the node as the yamux client.
//
// The first stream is opened by the node and is the control stream. It
// carries ControlMessage frames:
//
//	node    -> hello      {version, node_id}
//	gateway -> challenge  {challenge}
//	node    -> auth       {signature}
//	gateway -> auth_ok  | error {error}
//	gateway -> policy     {denied_domains}   now, and on every change
//	node    -> heartbeat                     every HeartbeatInterval
//
// Every other stream is opened by the gateway and is one relayed
// connection: a DialRequest frame, a DialResponse frame, then raw bytes in
// both directions with half-close. A node must never open a second stream.
//
// A frame is a 4-byte big-endian length followed by that much JSON.
//
// client/rust-relay implements the node side; change both together.
package relayproto

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

const (
	Version           = 1
	HeartbeatInterval = 20 * time.Second

	// MaxControlFrame leaves room for a large denylist from the gateway.
	MaxControlFrame = 1 << 20
	// MaxNodeFrame bounds what a node can make the gateway buffer.
	MaxNodeFrame = 4 << 10
)

const (
	TypeHello     = "hello"
	TypeChallenge = "challenge"
	TypeAuth      = "auth"
	TypeAuthOK    = "auth_ok"
	TypeError     = "error"
	TypePolicy    = "policy"
	TypeHeartbeat = "heartbeat"
)

type ControlMessage struct {
	Type          string   `json:"type"`
	Version       int      `json:"version,omitempty"`
	NodeID        string   `json:"node_id,omitempty"`
	Challenge     []byte   `json:"challenge,omitempty"`
	Signature     []byte   `json:"signature,omitempty"`
	Error         string   `json:"error,omitempty"`
	DeniedDomains []string `json:"denied_domains,omitempty"`
}

type DialRequest struct {
	Host string `json:"host"`
	Port uint16 `json:"port"`
}

// DialResponse codes. An empty code means connected.
const (
	CodeDenied  = "denied"  // the node's own egress policy refused the target
	CodeDNS     = "dns"     // the name did not resolve
	CodeConnect = "connect" // the target refused or was unreachable
	CodeTimeout = "timeout" // the target did not answer in time
	CodeBusy    = "busy"    // the node is at one of its own limits; try another
)

type DialResponse struct {
	Code string `json:"code,omitempty"`
}

func WriteFrame(w io.Writer, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	buf := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint32(buf, uint32(len(body)))
	_, err = w.Write(append(buf, body...))
	return err
}

// ReadFrame reads exactly one frame and nothing after it, so raw relay
// bytes that follow a DialResponse are left on the stream.
func ReadFrame(r io.Reader, max uint32, v any) error {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n == 0 || n > max {
		return fmt.Errorf("frame length %d out of range 1..%d", n, max)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}
