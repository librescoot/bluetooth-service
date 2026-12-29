package service

import (
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/fxamacker/cbor/v2"

	"github.com/librescoot/bluetooth-service/pkg/ble"
)

const testNRFVersion = "v2.11.0-ls"

// handshakeUSOCK answers version requests like the firmware after dropping the
// first ignoreRequests of them.
type handshakeUSOCK struct {
	svc            *Service
	ignoreRequests int

	mu                      sync.Mutex
	requests                int
	hello                   []int32
	streamEnabledUnanswered bool
	answered                bool
}

func (m *handshakeUSOCK) WriteWithFrameID(_ byte, data []byte) error {
	var message map[uint16]map[uint16]cbor.RawMessage
	if err := cbor.Unmarshal(data, &message); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	streamKey := uint16(ble.TypeDataStream) + uint16(ble.TypeDataStreamEnable)
	if raw, ok := message[uint16(ble.TypeDataStream)][streamKey]; ok && raw[0] == 1 && !m.answered {
		m.streamEnabledUnanswered = true
	}

	helloKey := uint16(ble.TypeBLEVersion) + uint16(ble.TypeBLEVersionHostSession)
	raw, ok := message[uint16(ble.TypeBLEVersion)][helloKey]
	if !ok {
		return nil
	}
	if err := cbor.Unmarshal(raw, &m.hello); err != nil {
		return err
	}
	m.requests++
	if m.requests > m.ignoreRequests {
		m.answered = true
		replyToVersionRequest(m.svc, testNRFVersion, m.hello)
	}
	return nil
}

func (m *handshakeUSOCK) Close() error { return nil }

func hasFault(t *testing.T, mr *miniredis.Miniredis, code int) bool {
	t.Helper()
	if !mr.Exists("ble:fault") {
		return false
	}
	faults, err := mr.SMembers("ble:fault")
	if err != nil {
		t.Fatal(err)
	}
	return slices.Contains(faults, strconv.Itoa(code))
}

func TestInitializeNRF52RetriesLostVersionRequest(t *testing.T) {
	s, mr := newVersionPushService(t)
	mock := &handshakeUSOCK{svc: s, ignoreRequests: 1}
	s.usock = mock

	version, err := s.InitializeNRF52()
	if err != nil || version != testNRFVersion {
		t.Fatalf("InitializeNRF52() = %q, %v, want %q", version, err, testNRFVersion)
	}
	if mock.streamEnabledUnanswered {
		t.Error("data stream enabled before the nRF answered")
	}
	if hasFault(t, mr, FaultNRFInit) {
		t.Error("nRF init fault set after a successful handshake")
	}
}

func TestSilentNRFRaisesFaultUntilVersionArrives(t *testing.T) {
	s, mr := newVersionPushService(t)
	mock := &handshakeUSOCK{svc: s, ignoreRequests: 1000}
	s.usock = mock

	if _, err := s.InitializeNRF52(); err == nil {
		t.Fatal("InitializeNRF52() succeeded without a version reply")
	}
	if !hasFault(t, mr, FaultNRFInit) {
		t.Fatal("nRF init fault not set after handshake timeout")
	}

	replyToVersionRequest(s, testNRFVersion, mock.hello)
	if hasFault(t, mr, FaultNRFInit) {
		t.Fatal("late version reply did not clear the nRF init fault")
	}
}

func TestInitializationOnClosedPortRaisesNoFault(t *testing.T) {
	s, mr := newVersionPushService(t)
	s.usock = nil

	if _, err := s.InitializeNRF52(); err == nil {
		t.Fatal("InitializeNRF52() succeeded without a port")
	}
	if hasFault(t, mr, FaultNRFInit) {
		t.Fatal("nRF init fault set while the port was handed over")
	}
}
