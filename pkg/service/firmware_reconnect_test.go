package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/librescoot/bluetooth-service/pkg/usock"
)

func newPTYService(t *testing.T, nrf *ptyNRF) (*Service, *miniredis.Miniredis) {
	t.Helper()
	base, mr := newVersionPushService(t)
	mr.HSet("vehicle", "state", "parked")
	s := New(base.ipc, base.ipc, base.log)
	s.SetSerialConfig(nrf.path, linkBaudDefault, func(p *usock.Payload) { s.HandleUSockMessage(p.ID, p) }, nil)
	t.Cleanup(s.Stop)
	return s, mr
}

type failingRecovery struct {
	firmwareUpdaterInterface
	svc *Service
}

func (r failingRecovery) RecoverFromDFU() error {
	_, _ = r.svc.ReconnectUSock()
	return errors.New("flash failed")
}

func TestBootstrapKeepsOnePortAfterFailedRecovery(t *testing.T) {
	nrf := newPTYNRF(t, "")
	s, _ := newPTYService(t, nrf)
	s.SetFirmwareUpdater(failingRecovery{svc: s})

	if err := s.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	if got := nrf.openPorts(); got != 1 {
		t.Fatalf("open ports after failed recovery = %d, want 1", got)
	}
	nrf.waitForStateSync(t)

	stopped := make(chan struct{})
	go func() { s.StopSubscriptions(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("subscriptions from the recovery attempt were never stopped")
	}
}

func TestFinishUpdateRequiresTargetVersion(t *testing.T) {
	const target = "v2.12.0-ls"
	for _, tc := range []struct {
		name, reported, status string
		wantFault              bool
	}{
		{"target version", target, "success", false},
		{"previous version", testNRFVersion, "failed:version", true},
		{"silent", "", "failed:reconnect", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			nrf := newPTYNRF(t, tc.reported)
			s, mr := newPTYService(t, nrf)
			fu := NewFirmwareUpdater(FirmwareUpdateConfig{SerialDevice: nrf.path}, s.log, s.ipc, s)

			err := fu.finishUpdate(&ZipPair{Version: target})
			if (err != nil) != tc.wantFault {
				t.Errorf("finishUpdate() error = %v, want error %t", err, tc.wantFault)
			}
			if got := mr.HGet("ble", "firmware-update-status"); got != tc.status {
				t.Errorf("status = %q, want %q", got, tc.status)
			}
			if got := hasFault(t, mr, FaultFirmwareUpdate); got != tc.wantFault {
				t.Errorf("firmware update fault = %t, want %t", got, tc.wantFault)
			}
			nrf.waitForStateSync(t)
		})
	}
}

func TestUpToDateFirmwareClearsUpdateFault(t *testing.T) {
	s, mr := newVersionPushService(t)
	dir := t.TempDir()
	for _, kind := range []string{"bl", "app"} {
		if err := os.WriteFile(filepath.Join(dir, "nrf-"+kind+"-"+testNRFVersion+".zip"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fu := NewFirmwareUpdater(FirmwareUpdateConfig{FirmwareDir: dir}, s.log, s.ipc, s)
	s.SetFault(FaultFirmwareUpdate, "reconnect after update failed")

	if _, err := fu.CheckAndUpdate(testNRFVersion); err != nil {
		t.Fatal(err)
	}
	if hasFault(t, mr, FaultFirmwareUpdate) {
		t.Fatal("update fault still set while the nRF runs the latest firmware")
	}
}
