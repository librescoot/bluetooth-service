package service

import (
	"errors"
	"fmt"
	"time"

	"github.com/librescoot/bluetooth-service/pkg/ble"
)

const (
	nrfHandshakeAttempts = 4
	// Each attempt also waits up to hostSessionAckTimeout in negotiateHostSession.
	nrfHandshakeRetryDelay = 200 * time.Millisecond
)

// InitializeNRF52 initializes communication with the nRF52 and returns the
// firmware version it reports. A silent nRF still receives every init frame,
// but the call fails and raises FaultNRFInit; the version handler clears the
// fault as soon as a version arrives.
func (s *Service) InitializeNRF52() (string, error) {
	if s.link != nil {
		s.link.holdInitialization()
		defer s.link.releaseInitialization()
	}
	s.nrfInitMu.Lock()
	defer s.nrfInitMu.Unlock()

	var initErrors []error
	s.invalidateNRFTimeRequest()
	s.log.Infof("Starting nRF52 initialization...")

	// 1. Disable data streaming
	if err := writeUARTMessage(s.GetUSock(), ble.TypeDataStream, ble.TypeDataStreamEnable, 0); err != nil {
		s.log.Warnf(" failed to disable data streaming: %v", err)
		initErrors = append(initErrors, fmt.Errorf("disable data stream: %w", err))
	} else {
		s.log.Debugf("Sent Disable Data Streaming command")
	}
	time.Sleep(50 * time.Millisecond)

	// 2. Request the firmware version and negotiate optional host capabilities.
	version, err := s.requestNRFVersion()
	if err != nil {
		s.log.Warnf(" nRF52 version handshake failed: %v", err)
		initErrors = append(initErrors, fmt.Errorf("version handshake: %w", err))
	}
	time.Sleep(50 * time.Millisecond)

	// 3. Publish the MDB version; the nRF does not re-request it after a restart.
	if err := s.pushMDBVersion(); err != nil {
		s.log.Warnf(" failed to send MDB firmware version: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	// 4. Request BLE MAC address
	if err := writeUARTMessage(s.GetUSock(), ble.TypeBLEParam, ble.TypeBLEParamMACAddress, 0); err != nil {
		s.log.Warnf(" failed to request BLE MAC address: %v", err)
		initErrors = append(initErrors, fmt.Errorf("request BLE MAC address: %w", err))
	} else {
		s.log.Debugf("Sent Request BLE MAC Address command")
	}
	time.Sleep(50 * time.Millisecond)

	// 5. Enable data streaming
	if err := writeUARTMessage(s.GetUSock(), ble.TypeDataStream, ble.TypeDataStreamEnable, 1); err != nil {
		s.log.Warnf(" failed to enable data streaming: %v", err)
		initErrors = append(initErrors, fmt.Errorf("enable data stream: %w", err))
	} else {
		s.log.Debugf("Sent Enable Data Streaming command")
	}
	time.Sleep(50 * time.Millisecond)

	// 6. Sync data stream
	if err := writeUARTMessage(s.GetUSock(), ble.TypeDataStream, ble.TypeDataStreamSync, 1); err != nil {
		s.log.Warnf(" Failed to sync data stream: %v", err)
		initErrors = append(initErrors, fmt.Errorf("sync data stream: %w", err))
	} else {
		s.log.Debugf("Sent Data Stream Sync command")
	}
	time.Sleep(50 * time.Millisecond)

	// 7. Start advertising (No Whitelist)
	if err := writeUARTMessage(s.GetUSock(), ble.TypeBLECommand, ble.SubType(ble.BLECommandAdvRestartNoWhitelist), 0); err != nil {
		s.log.Warnf(" failed to send command to restart advertising without whitelist: %v", err)
		initErrors = append(initErrors, fmt.Errorf("restart advertising: %w", err))
	} else {
		s.log.Debugf("Sent command to restart advertising without whitelist")
	}

	if err := errors.Join(initErrors...); err != nil {
		err = fmt.Errorf("nRF52 initialization: %w", err)
		// Without a port, shutdown or a firmware update took it over mid-init.
		if s.GetUSock() != nil {
			s.SetFault(FaultNRFInit, err.Error())
			// The version handler may have cleared the fault before it was raised.
			select {
			case <-s.versionRxCh:
				s.ClearFault(FaultNRFInit)
			default:
			}
		}
		return "", err
	}
	s.log.Infof("nRF52 initialization complete")
	return version, nil
}

// requestNRFVersion asks for the firmware version until the nRF answers.
// Retries renegotiate the host session because a bare version request resets
// the capabilities on the nRF. Firmware without HOST_SESSION support ignores
// the additional parameter and still returns its version string.
func (s *Service) requestNRFVersion() (string, error) {
	select {
	case <-s.versionRxCh:
	default:
	}
	for range nrfHandshakeAttempts {
		if err := s.negotiateHostSession(); err != nil {
			return "", err
		}
		select {
		case version := <-s.versionRxCh:
			return version, nil
		case <-time.After(nrfHandshakeRetryDelay):
		}
	}
	return "", fmt.Errorf("no version response after %d requests", nrfHandshakeAttempts)
}

// ShutdownNRF52 leaves the persistent nRF UART quiet at its 115200 boot baud
// before bluetooth-service exits. This allows either service implementation to
// initialize immediately after a process restart or MDB soft reboot.
func (s *Service) ShutdownNRF52() {
	// Block new reconnects before waiting for the current lifecycle owner.
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()

	s.reconnectMu.Lock()
	defer s.reconnectMu.Unlock()

	if s.link != nil {
		// Stop keepalives and wait for any negotiation or fallback to release the
		// UART before draining state updates.
		s.link.Suspend()
		defer s.link.Stop()
	}

	// A final power-state update may still be in flight as systemd stops this
	// service. Drain subscriptions before touching the UART, then replay the
	// current state once while the link is stable.
	s.StopSubscriptions()
	if s.ipc != nil {
		if state, err := s.ipc.HGet("power-manager", "state"); err == nil && state != "" && state != "running" {
			if err := s.UpdatePowerManagementState(state); err != nil {
				s.log.Warnf("failed to send final power state %q on shutdown: %v", state, err)
			}
		}
	}

	sock := s.GetUSock()
	if sock == nil {
		return
	}
	if err := writeUARTMessage(sock, ble.TypeDataStream, ble.TypeDataStreamEnable, 0); err != nil {
		s.log.Warnf("failed to disable data stream on shutdown: %v", err)
	} else {
		s.log.Infof("Disabled nRF data stream on shutdown")
		// Keep BAUD_SET behind the stream-disable frame on the wire.
		time.Sleep(50 * time.Millisecond)
	}

	if s.link != nil {
		if err := s.link.EnsureLinkBaud(linkBaudDefault); err != nil {
			s.log.Warnf("failed to restore nRF boot baud on shutdown: %v", err)
		}
	}
}

// RestartAdvertisingWithoutWhitelist sends command to restart advertising without whitelist
func (s *Service) RestartAdvertisingWithoutWhitelist() error {
	if err := writeUARTMessage(s.GetUSock(), ble.TypeBLECommand, ble.SubType(ble.BLECommandAdvRestartNoWhitelist), 0); err != nil {
		return fmt.Errorf("failed to send advertising restart command: %w", err)
	}
	s.log.Debugf("Sent command to restart advertising without whitelist")
	return nil
}
