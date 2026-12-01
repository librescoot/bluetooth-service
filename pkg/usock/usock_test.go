package usock

import (
	"bytes"
	"encoding/hex"
	"errors"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/librescoot/bluetooth-service/pkg/logger"
)

type memoryPort struct{ bytes.Buffer }

func (p *memoryPort) Close() error { return nil }

func TestWriteAfterCloseDoesNotTouchPort(t *testing.T) {
	port := &memoryPort{}
	u := &USOCK{port: port, stopChan: make(chan struct{}), log: logger.NewLogger(nil, logger.LogLevelNone)}
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}
	if err := u.WriteWithFrameID(0x20, []byte{1}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("write after close: got %v, want os.ErrClosed", err)
	}
	if port.Len() != 0 {
		t.Fatal("write touched the closed UART")
	}
}

func TestWritePreservesPortError(t *testing.T) {
	port, err := os.CreateTemp(t.TempDir(), "uart")
	if err != nil {
		t.Fatal(err)
	}
	if err := port.Close(); err != nil {
		t.Fatal(err)
	}
	u := &USOCK{port: port, stopChan: make(chan struct{}), log: logger.NewLogger(nil, logger.LogLevelNone)}
	if err := u.WriteWithFrameID(0x20, []byte{1}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("write with externally closed port: got %v, want os.ErrClosed", err)
	}
}

func TestExtendedTransportRedactsPayloadAndFrameDumps(t *testing.T) {
	for _, tc := range []struct {
		name    string
		subtype uint16
		value   interface{}
	}{
		{"hash request", 0x0401, "hash:read:1234abcd:20:battery:0/serial-number"},
		{"hash response", 0x0402, "r:p:1234abcd:0:WyJzZWNyZXQtaWRlbnRpdHkiXQ"},
		{"byte request", 0x0401, []byte("hash:read:1234abcd:20:battery:0/private-field")},
		{"malformed payload", 0, "hash:read:1234abcd:20:battery:0/private-field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := cbor.Marshal(map[uint16]map[uint16]interface{}{0x0400: {tc.subtype: tc.value}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.subtype == 0 {
				data = []byte(tc.value.(string))
			}
			var output bytes.Buffer
			port := &memoryPort{}
			u := &USOCK{port: port, log: logger.NewLogger(log.New(&output, "", 0), logger.LogLevelDebug)}
			if err := u.WriteWithFrameID(0x00, data); err != nil {
				t.Fatal(err)
			}
			wire := append([]byte(nil), port.Bytes()...)
			var received *Payload
			u.SetSyncFrameIDs(0x00)
			u.readBootNS = 12345
			u.readBootValid = true
			u.handler = func(payload *Payload) { received = payload }
			for _, b := range wire {
				u.processByte(b)
			}
			if received == nil || !received.ReceiptValid || received.ReceiptBootNS != 12345 || !bytes.Equal(received.Data, data) {
				t.Fatal("redaction changed transmitted/received payload")
			}
			logs := output.String()
			for _, forbidden := range []string{
				"TX Payload:", "RX Payload:", "TX Complete Frame:",
				hex.EncodeToString(data), hex.EncodeToString(wire),
				"1234abcd", "serial-number", "private-field", "WyJzZWNyZXQtaWRlbnRpdHkiXQ",
			} {
				if strings.Contains(logs, forbidden) {
					t.Fatalf("sensitive transport log: %s", logs)
				}
			}
			if !strings.Contains(logs, "TX Frame: ID=0x00") || !strings.Contains(logs, "RX Frame: ID=0x00") {
				t.Fatal("safe transport metadata missing")
			}
		})
	}
}

func TestOtherTransportFrameLoggingUnchanged(t *testing.T) {
	var output bytes.Buffer
	port := &memoryPort{}
	u := &USOCK{port: port, log: logger.NewLogger(log.New(&output, "", 0), logger.LogLevelDebug)}
	data := []byte{1, 2, 3}
	if err := u.WriteWithFrameID(0x20, data); err != nil {
		t.Fatal(err)
	}
	for _, b := range port.Bytes() {
		u.processByte(b)
	}
	for _, expected := range []string{"TX Payload: 010203", "RX Payload: 010203", "TX Complete Frame:"} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("missing %q", expected)
		}
	}
}

func encodeFrames(t *testing.T, frames ...[]byte) []byte {
	t.Helper()
	port := &memoryPort{}
	u := &USOCK{port: port, log: logger.NewLogger(nil, logger.LogLevelNone)}
	for _, f := range frames {
		if err := u.WriteWithFrameID(f[0], f[1:]); err != nil {
			t.Fatal(err)
		}
	}
	return port.Bytes()
}

func parseSync(wire []byte) []*Payload {
	var got []*Payload
	u := &USOCK{log: logger.NewLogger(nil, logger.LogLevelNone), handler: func(p *Payload) { got = append(got, p) }}
	u.SetSyncFrameIDs(0x20, 0x40)
	for _, b := range wire {
		u.processByte(b)
	}
	return got
}

func TestParserAcceptsFrameAfterRepeatedSyncByte(t *testing.T) {
	frame := encodeFrames(t, []byte{0x20, 1, 2, 3})
	for _, prefix := range [][]byte{{SyncByte1}, {SyncByte1, SyncByte1}, {0x00, SyncByte1}} {
		got := parseSync(append(append([]byte{}, prefix...), frame...))
		if len(got) != 1 || !bytes.Equal(got[0].Data, []byte{1, 2, 3}) {
			t.Fatalf("prefix %x: got %d frames", prefix, len(got))
		}
	}
}

func TestParserZeroLengthFrameKeepsFollowingFrame(t *testing.T) {
	got := parseSync(encodeFrames(t, []byte{0x20}, []byte{0x40, 9}))
	if len(got) != 2 || got[0].ID != 0x20 || got[0].Size != 0 || got[1].ID != 0x40 || !bytes.Equal(got[1].Data, []byte{9}) {
		t.Fatalf("got %d frames: %+v", len(got), got)
	}
}

func TestQueuedFramesKeepArrivalOrder(t *testing.T) {
	const n = 200
	frames := make([][]byte, n)
	for i := range frames {
		frames[i] = []byte{byte(i % 3 * 0x20), byte(i)}
	}
	wire := encodeFrames(t, frames...)

	received := make(chan byte, n)
	u := &USOCK{
		port:     &memoryPort{},
		stopChan: make(chan struct{}),
		log:      logger.NewLogger(nil, logger.LogLevelNone),
		handler:  func(p *Payload) { received <- p.Data[0] },
	}
	t.Cleanup(func() { _ = u.Close() })
	for _, b := range wire {
		u.processByte(b)
	}
	for i := 0; i < n; i++ {
		if got := <-received; got != byte(i) {
			t.Fatalf("frame %d delivered as %d", i, got)
		}
	}
}
