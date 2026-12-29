package service

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"golang.org/x/sys/unix"

	"github.com/librescoot/bluetooth-service/pkg/ble"
	"github.com/librescoot/bluetooth-service/pkg/usock"
)

// ptyNRF is an nRF on the far end of a pseudo-terminal. It always answers the
// bootloader version probe, and answers application version requests with
// version unless that is empty.
type ptyNRF struct {
	path    string
	master  *os.File
	version string
	// vehicleFrames counts vehicle-state pushes from the state sync.
	vehicleFrames atomic.Int64
}

func newPTYNRF(t *testing.T, version string) *ptyNRF {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	nrf := &ptyNRF{path: fmt.Sprintf("/dev/pts/%d", n), master: master, version: version}

	// Keep one descriptor open so the master never sees a hangup between opens.
	keep, err := os.OpenFile(nrf.path, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = keep.Close() })
	go nrf.serve()
	return nrf
}

// openPorts counts the service's descriptors on the pseudo-terminal.
func (n *ptyNRF) openPorts() int {
	count := -1 // the descriptor newPTYNRF keeps open
	fds, _ := filepath.Glob("/proc/self/fd/*")
	for _, fd := range fds {
		if target, err := os.Readlink(fd); err == nil && target == n.path {
			count++
		}
	}
	return count
}

func (n *ptyNRF) waitForStateSync(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if n.vehicleFrames.Load() > 0 {
			return
		}
	}
	t.Error("no vehicle state reached the nRF")
}

func (n *ptyNRF) serve() {
	probe := slipEncode([]byte{nrfDFUOpFirmwareVersion, nrfDFUImageIdxBootloader})
	var pending []byte
	buf := make([]byte, 4096)
	for {
		read, err := n.master.Read(buf)
		if err != nil {
			return
		}
		pending = append(pending, buf[:read]...)
		if i := bytes.Index(pending, probe); i >= 0 {
			pending = pending[i+len(probe):]
			response := make([]byte, 16)
			copy(response, []byte{nrfDFUOpResponse, nrfDFUOpFirmwareVersion, nrfDFUResCodeSuccess, 0x02, 1})
			_, _ = n.master.Write(slipEncode(response))
		}
		for {
			start := bytes.Index(pending, []byte{usock.SyncByte1, usock.SyncByte2})
			if start < 0 || len(pending) < start+9 {
				break
			}
			size := int(binary.LittleEndian.Uint16(pending[start+3:]))
			if len(pending) < start+9+size {
				break
			}
			payload := pending[start+7 : start+7+size]
			n.handle(payload)
			pending = pending[start+9+size:]
		}
	}
}

func (n *ptyNRF) handle(payload []byte) {
	var message map[uint16]map[uint16]cbor.RawMessage
	if cbor.Unmarshal(payload, &message) != nil {
		return
	}
	if _, ok := message[uint16(ble.TypeVehicleState)]; ok {
		n.vehicleFrames.Add(1)
	}
	base := uint16(ble.TypeBLEVersion)
	raw, ok := message[base][base+uint16(ble.TypeBLEVersionHostSession)]
	if !ok || n.version == "" {
		return
	}
	var hello []int32
	if cbor.Unmarshal(raw, &hello) != nil {
		return
	}
	_, _ = n.master.Write(usockFrame(byte(base&0xff), versionReply(n.version, hello)))
}

func usockFrame(id byte, payload []byte) []byte {
	frame := []byte{usock.SyncByte1, usock.SyncByte2, id}
	frame = binary.LittleEndian.AppendUint16(frame, uint16(len(payload)))
	frame = binary.LittleEndian.AppendUint16(frame, crc16ARC(frame))
	frame = append(frame, payload...)
	return binary.LittleEndian.AppendUint16(frame, crc16ARC(payload))
}

func crc16ARC(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc ^= uint16(b)
		for range 8 {
			carry := crc & 1
			crc >>= 1
			if carry != 0 {
				crc ^= 0xA001
			}
		}
	}
	return crc
}
