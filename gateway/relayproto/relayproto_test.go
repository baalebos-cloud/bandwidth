package relayproto

import (
	"bytes"
	"io"
	"testing"
)

func TestFrameRoundTripLeavesFollowingBytes(t *testing.T) {
	var buf bytes.Buffer
	WriteFrame(&buf, DialResponse{Code: CodeBusy})
	buf.WriteString("raw")
	var got DialResponse
	if err := ReadFrame(&buf, MaxNodeFrame, &got); err != nil || got.Code != CodeBusy {
		t.Fatalf("got %+v, %v", got, err)
	}
	if rest, _ := io.ReadAll(&buf); string(rest) != "raw" {
		t.Fatalf("ReadFrame consumed relay bytes; left %q", rest)
	}
}

func TestReadFrameRejectsBadLengths(t *testing.T) {
	for name, in := range map[string][]byte{
		"empty":     {0, 0, 0, 0},
		"oversized": {0xff, 0xff, 0xff, 0xff},
		"truncated": {0, 0, 0, 9, '{'},
	} {
		if err := ReadFrame(bytes.NewReader(in), MaxNodeFrame, &DialRequest{}); err == nil {
			t.Errorf("%s frame accepted", name)
		}
	}
}
