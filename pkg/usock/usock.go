package usock

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/librescoot/bluetooth-service/pkg/logger"
	"github.com/tarm/serial"
	"golang.org/x/sys/unix"
)

const (
	MaxPayloadLength = 1024
	SyncByte1        = 0xF6
	SyncByte2        = 0xD9
)

// dispatchQueueLen bounds frames waiting for the ordered handler worker. When
// it is full the read loop drops the newest frame rather than block: a blocked
// reader would stall the inline OTA/file frames and overrun the kernel UART
// buffer, losing bytes mid-frame instead of whole frames.
const dispatchQueueLen = 256

const (
	StateSync1 = iota
	StateSync2
	StateFrameID
	StatePayloadLen1
	StatePayloadLen2
	StateHeaderCRC1
	StateHeaderCRC2
	StatePayload
	StatePayloadCRC1
	StatePayloadCRC2
)

type State int

// Frame wire format is sync, ID, little-endian length, header CRC, payload, payload CRC.
// Both checksums use CRC-16/ARC; the header CRC covers the bytes through length.
type Frame struct {
	ID         byte
	PayloadLen uint16
	HeaderCRC  uint16
	Payload    []byte
	PayloadCRC uint16
}

// Payload is the validated frame data delivered to the handler.
type Payload struct {
	ID            byte
	Data          []byte
	Size          int
	ReceiptBootNS int64
	ReceiptValid  bool
}

// Stats holds link-quality counters, cumulative since the port was opened.
// Consumers compute deltas; used by the link manager to detect a peer talking
// at a different baud rate (garbage storm).
type Stats struct {
	SyncDiscards    uint64 // bytes discarded while hunting for the sync sequence
	HeaderCRCFails  uint64 // frames rejected on header CRC
	PayloadCRCFails uint64 // frames rejected on payload CRC
	DispatchDrops   uint64 // valid frames dropped because the handler queue was full
}

type USOCK struct {
	port          io.ReadWriteCloser
	handler       func(*Payload)
	errorHandler  func(error)
	log           *logger.Logger
	stopChan      chan struct{}
	stopOnce      sync.Once
	wg            sync.WaitGroup
	state         State
	frame         Frame
	buffer        []byte
	readBootNS    int64
	readBootValid bool
	mu            sync.Mutex

	// frame IDs whose handler runs synchronously in the read loop instead of on
	// the dispatch worker
	syncFrameIDs map[byte]bool

	// All other frames go to one FIFO worker. Frames from the nRF do not use a
	// fixed frame ID per message type, so ordering cannot be keyed by frame ID.
	// Handlers on this worker must not wait for another inbound frame.
	dispatchOnce sync.Once
	dispatch     chan *Payload
	dropping     bool

	statsMu sync.Mutex
	stats   Stats
}

var crc16Table = []uint16{
	0x0000, 0xC0C1, 0xC181, 0x0140, 0xC301, 0x03C0, 0x0280, 0xC241, 0xC601, 0x06C0, 0x0780, 0xC741,
	0x0500, 0xC5C1, 0xC481, 0x0440, 0xCC01, 0x0CC0, 0x0D80, 0xCD41, 0x0F00, 0xCFC1, 0xCE81, 0x0E40,
	0x0A00, 0xCAC1, 0xCB81, 0x0B40, 0xC901, 0x09C0, 0x0880, 0xC841, 0xD801, 0x18C0, 0x1980, 0xD941,
	0x1B00, 0xDBC1, 0xDA81, 0x1A40, 0x1E00, 0xDEC1, 0xDF81, 0x1F40, 0xDD01, 0x1DC0, 0x1C80, 0xDC41,
	0x1400, 0xD4C1, 0xD581, 0x1540, 0xD701, 0x17C0, 0x1680, 0xD641, 0xD201, 0x12C0, 0x1380, 0xD341,
	0x1100, 0xD1C1, 0xD081, 0x1040, 0xF001, 0x30C0, 0x3180, 0xF141, 0x3300, 0xF3C1, 0xF281, 0x3240,
	0x3600, 0xF6C1, 0xF781, 0x3740, 0xF501, 0x35C0, 0x3480, 0xF441, 0x3C00, 0xFCC1, 0xFD81, 0x3D40,
	0xFF01, 0x3FC0, 0x3E80, 0xFE41, 0xFA01, 0x3AC0, 0x3B80, 0xFB41, 0x3900, 0xF9C1, 0xF881, 0x3840,
	0x2800, 0xE8C1, 0xE981, 0x2940, 0xEB01, 0x2BC0, 0x2A80, 0xEA41, 0xEE01, 0x2EC0, 0x2F80, 0xEF41,
	0x2D00, 0xEDC1, 0xEC81, 0x2C40, 0xE401, 0x24C0, 0x2580, 0xE541, 0x2700, 0xE7C1, 0xE681, 0x2640,
	0x2200, 0xE2C1, 0xE381, 0x2340, 0xE101, 0x21C0, 0x2080, 0xE041, 0xA001, 0x60C0, 0x6180, 0xA141,
	0x6300, 0xA3C1, 0xA281, 0x6240, 0x6600, 0xA6C1, 0xA781, 0x6740, 0xA501, 0x65C0, 0x6480, 0xA441,
	0x6C00, 0xACC1, 0xAD81, 0x6D40, 0xAF01, 0x6FC0, 0x6E80, 0xAE41, 0xAA01, 0x6AC0, 0x6B80, 0xAB41,
	0x6900, 0xA9C1, 0xA881, 0x6840, 0x7800, 0xB8C1, 0xB981, 0x7940, 0xBB01, 0x7BC0, 0x7A80, 0xBA41,
	0xBE01, 0x7EC0, 0x7F80, 0xBF41, 0x7D00, 0xBDC1, 0xBC81, 0x7C40, 0xB401, 0x74C0, 0x7580, 0xB541,
	0x7700, 0xB7C1, 0xB681, 0x7640, 0x7200, 0xB2C1, 0xB381, 0x7340, 0xB101, 0x71C0, 0x7080, 0xB041,
	0x5000, 0x90C1, 0x9181, 0x5140, 0x9301, 0x53C0, 0x5280, 0x9241, 0x9601, 0x56C0, 0x5780, 0x9741,
	0x5500, 0x95C1, 0x9481, 0x5440, 0x9C01, 0x5CC0, 0x5D80, 0x9D41, 0x5F00, 0x9FC1, 0x9E81, 0x5E40,
	0x5A00, 0x9AC1, 0x9B81, 0x5B40, 0x9901, 0x59C0, 0x5880, 0x9841, 0x8801, 0x48C0, 0x4980, 0x8941,
	0x4B00, 0x8BC1, 0x8A81, 0x4A40, 0x4E00, 0x8EC1, 0x8F81, 0x4F40, 0x8D01, 0x4DC0, 0x4C80, 0x8C41,
	0x4400, 0x84C1, 0x8581, 0x4540, 0x8701, 0x47C0, 0x4680, 0x8641, 0x8201, 0x42C0, 0x4380, 0x8341,
	0x4100, 0x81C1, 0x8081, 0x4040,
}

func New(devicePath string, baudRate int, handler func(*Payload), log *logger.Logger) (*USOCK, error) {
	if err := clearUARTAttributes(devicePath); err != nil {
		return nil, fmt.Errorf("failed to clear UART attributes: %v", err)
	}

	config := &serial.Config{
		Name:        devicePath,
		Baud:        baudRate,
		Size:        8,
		Parity:      serial.ParityNone,
		StopBits:    serial.Stop1,
		ReadTimeout: 500 * time.Millisecond,
	}

	port, err := serial.OpenPort(config)
	if err != nil {
		return nil, fmt.Errorf("failed to open serial port: %v", err)
	}

	usock := &USOCK{
		port:         port,
		handler:      handler,
		errorHandler: nil,
		log:          log,
		stopChan:     make(chan struct{}),
		state:        StateSync1,
		buffer:       make([]byte, 0, 256),
	}

	usock.wg.Add(1)
	go usock.readLoop()

	return usock, nil
}

func clearUARTAttributes(devicePath string) error {
	// With tarm/serial, we can't directly manipulate the terminal attributes
	// Instead, we'll open the port with default settings and then close it
	config := &serial.Config{
		Name:        devicePath,
		Baud:        9600,
		Size:        8,
		Parity:      serial.ParityNone,
		StopBits:    serial.Stop1,
		ReadTimeout: 0,
	}

	port, err := serial.OpenPort(config)
	if err != nil {
		return fmt.Errorf("failed to open serial port for attribute clearing: %v", err)
	}

	err = port.Close()
	if err != nil {
		return fmt.Errorf("failed to close serial port after attribute clearing: %v", err)
	}

	time.Sleep(100 * time.Millisecond)

	return nil
}

// WriteWithFrameID holds the UART lock for a complete encoded frame so writers cannot interleave.
func (u *USOCK) WriteWithFrameID(frameID byte, data []byte) error {
	u.mu.Lock()
	defer u.mu.Unlock()

	select {
	case <-u.stopChan:
		return fmt.Errorf("USOCK write: %w", os.ErrClosed)
	default:
	}

	if len(data) > MaxPayloadLength {
		return fmt.Errorf("payload size exceeds maximum length of %d bytes", MaxPayloadLength)
	}

	frame := Frame{
		ID:         frameID,
		PayloadLen: uint16(len(data)),
		Payload:    data,
	}

	header := []byte{SyncByte1, SyncByte2, frame.ID}
	lenBytes := make([]byte, 2)
	binary.LittleEndian.PutUint16(lenBytes, frame.PayloadLen)
	header = append(header, lenBytes...)

	frame.HeaderCRC = calculateCRC16(header, 0)

	frame.PayloadCRC = calculateCRC16(frame.Payload, 0)

	u.log.Debugf("TX Frame: ID=0x%02x, Len=%d, HeaderCRC=0x%04x, PayloadCRC=0x%04x",
		frame.ID, frame.PayloadLen, frame.HeaderCRC, frame.PayloadCRC)

	// Extended commands/responses share frame ID 0x00 with other services.
	// Redact the whole shared ID so malformed CBOR cannot bypass redaction.
	if frame.ID != 0x00 {
		u.log.Debugf("TX Payload: %s", hex.EncodeToString(frame.Payload))
	}

	completeFrame := make([]byte, 0, 7+len(frame.Payload)+2)

	completeFrame = append(completeFrame, header...)

	completeFrame = append(completeFrame, byte(frame.HeaderCRC&0xFF), byte((frame.HeaderCRC>>8)&0xFF))

	completeFrame = append(completeFrame, frame.Payload...)

	completeFrame = append(completeFrame, byte(frame.PayloadCRC&0xFF), byte((frame.PayloadCRC>>8)&0xFF))

	if frame.ID != 0x00 {
		u.log.Debugf("TX Complete Frame: %s", hex.EncodeToString(completeFrame))
	}

	if _, err := u.port.Write(completeFrame); err != nil {
		return fmt.Errorf("failed to write frame: %w", err)
	}

	return nil
}

func (u *USOCK) Write(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("cannot write empty data")
	}

	frameID := data[0]
	payload := data[1:]

	return u.WriteWithFrameID(frameID, payload)
}

func (u *USOCK) SetErrorHandler(handler func(error)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.errorHandler = handler
}

// SetSyncFrameIDs marks frame IDs whose payload handler is invoked synchronously
// from the read loop, preserving frame order. Must be called before traffic with
// these frame IDs arrives (i.e. right after New).
func (u *USOCK) SetSyncFrameIDs(ids ...byte) {
	m := make(map[byte]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	u.syncFrameIDs = m
}

func (u *USOCK) GetStats() Stats {
	u.statsMu.Lock()
	defer u.statsMu.Unlock()
	return u.stats
}

// Close closes the USOCK connection. Idempotent — safe to call multiple times.
// The dispatch worker is not part of wg: a handler may itself close this
// USOCK (DFU), and Close must not wait for that handler to return.
func (u *USOCK) Close() error {
	var err error
	u.stopOnce.Do(func() {
		close(u.stopChan)
		err = u.port.Close()
		u.wg.Wait()
	})
	return err
}

func (u *USOCK) readLoop() {
	defer u.wg.Done()

	// bulk reads: at 1 Mbaud the link carries up to ~100 KB/s and per-byte reads
	// burn CPU on syscalls; the byte-wise state machine is fed from the chunk
	buf := make([]byte, 4096)
	u.log.Debugf("Starting serial read loop")

	for {
		select {
		case <-u.stopChan:
			return
		default:
			n, err := u.port.Read(buf)
			if err != nil {
				select {
				case <-u.stopChan:
					return
				default:
				}
				if err != io.EOF {
					u.log.Errorf("Error reading from serial port: %v", err)
					u.mu.Lock()
					if u.errorHandler != nil {
						go u.errorHandler(fmt.Errorf("serial read error: %v", err))
					}
					u.mu.Unlock()
					time.Sleep(10 * time.Millisecond)
				}
				continue
			}

			// Capture the read before frame parsing or asynchronous dispatch can delay it.
			var ts unix.Timespec
			u.readBootValid = unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts) == nil
			u.readBootNS = int64(ts.Sec)*int64(time.Second) + int64(ts.Nsec)
			for i := 0; i < n; i++ {
				u.processByte(buf[i])
			}
		}
	}
}

func (u *USOCK) processByte(b byte) {
	switch u.state {
	case StateSync1:
		if b == SyncByte1 {
			u.state = StateSync2
			u.buffer = u.buffer[:0] // Clear buffer
			u.buffer = append(u.buffer, b)
		} else {
			u.statsMu.Lock()
			u.stats.SyncDiscards++
			u.statsMu.Unlock()
		}
	case StateSync2:
		switch b {
		case SyncByte2:
			u.state = StateFrameID
			u.buffer = append(u.buffer, b)
		case SyncByte1:
			// a repeated first sync byte may itself start the frame
		default:
			u.state = StateSync1
		}
	case StateFrameID:
		u.frame.ID = b
		u.buffer = append(u.buffer, b)
		u.state = StatePayloadLen1
	case StatePayloadLen1:
		u.frame.PayloadLen = uint16(b)
		u.buffer = append(u.buffer, b)
		u.state = StatePayloadLen2
	case StatePayloadLen2:
		u.frame.PayloadLen |= uint16(b) << 8
		u.buffer = append(u.buffer, b)
		u.state = StateHeaderCRC1

		if u.frame.PayloadLen > MaxPayloadLength {
			u.log.Debugf("RX Error: Invalid payload length: %d (max: %d)",
				u.frame.PayloadLen, MaxPayloadLength)
			u.state = StateSync1
		}
	case StateHeaderCRC1:
		u.frame.HeaderCRC = uint16(b)
		u.state = StateHeaderCRC2
	case StateHeaderCRC2:
		u.frame.HeaderCRC |= uint16(b) << 8

		calculatedCRC := calculateCRC16(u.buffer, 0)

		if calculatedCRC != u.frame.HeaderCRC {
			u.log.Debugf("RX Error: Invalid header CRC: calculated=0x%04x, received=0x%04x",
				calculatedCRC, u.frame.HeaderCRC)
			u.statsMu.Lock()
			u.stats.HeaderCRCFails++
			u.statsMu.Unlock()
			u.state = StateSync1
			return
		}

		u.frame.Payload = make([]byte, 0, u.frame.PayloadLen)
		u.buffer = u.buffer[:0]
		u.state = StatePayload
		if u.frame.PayloadLen == 0 {
			u.state = StatePayloadCRC1
		}
	case StatePayload:
		u.frame.Payload = append(u.frame.Payload, b)
		u.buffer = append(u.buffer, b)

		if uint16(len(u.frame.Payload)) >= u.frame.PayloadLen {
			u.state = StatePayloadCRC1
		}
	case StatePayloadCRC1:
		u.frame.PayloadCRC = uint16(b)
		u.state = StatePayloadCRC2
	case StatePayloadCRC2:
		u.frame.PayloadCRC |= uint16(b) << 8

		calculatedCRC := calculateCRC16(u.buffer, 0)

		if calculatedCRC != u.frame.PayloadCRC {
			u.log.Debugf("RX Error: Invalid payload CRC: calculated=0x%04x, received=0x%04x",
				calculatedCRC, u.frame.PayloadCRC)
			u.statsMu.Lock()
			u.stats.PayloadCRCFails++
			u.statsMu.Unlock()
			u.state = StateSync1
			return
		}

		u.log.Debugf("RX Frame: ID=0x%02x, Len=%d, HeaderCRC=0x%04x, PayloadCRC=0x%04x",
			u.frame.ID, u.frame.PayloadLen, u.frame.HeaderCRC, u.frame.PayloadCRC)
		if u.frame.ID != 0x00 {
			u.log.Debugf("RX Payload: %s", hex.EncodeToString(u.frame.Payload))
		}

		// Create a copy of the payload to avoid data races
		payload := make([]byte, len(u.frame.Payload))
		copy(payload, u.frame.Payload)

		if u.handler != nil {
			p := &Payload{
				ReceiptBootNS: u.readBootNS,
				ReceiptValid:  u.readBootValid,
				ID:            u.frame.ID,
				Data:          payload,
				Size:          len(payload),
			}
			if u.syncFrameIDs[u.frame.ID] {
				u.handler(p)
			} else {
				u.enqueue(p)
			}
		}

		u.state = StateSync1
	}
}

func (u *USOCK) enqueue(p *Payload) {
	u.dispatchOnce.Do(func() {
		u.dispatch = make(chan *Payload, dispatchQueueLen)
		go u.dispatchLoop(u.dispatch)
	})
	select {
	case u.dispatch <- p:
		if u.dropping {
			u.dropping = false
			u.log.Infof("RX dispatch queue drained; resumed frame delivery")
		}
	default:
		if !u.dropping {
			u.dropping = true
			u.log.Warnf("RX dispatch queue full; dropping frames until the handler catches up")
		}
		u.statsMu.Lock()
		u.stats.DispatchDrops++
		u.statsMu.Unlock()
	}
}

func (u *USOCK) dispatchLoop(queue <-chan *Payload) {
	for {
		select {
		case <-u.stopChan:
			return
		case p := <-queue:
			u.handler(p)
		}
	}
}

// calculateCRC16 implements the CRC-16/ARC checksum required by USOCK frames.
func calculateCRC16(data []byte, seed uint16) uint16 {
	crc := seed
	for _, b := range data {
		idx := uint16(crc^uint16(b)) & 0xff
		crc = (crc >> 8) ^ crc16Table[idx]
	}
	return crc
}
