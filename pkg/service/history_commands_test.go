package service

import (
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestHistoryChunkAtSmallMTU(t *testing.T) {
	data := []byte(`{"trips":[{"id":"abc","distance_m":1234}]}`)
	snapshot := &historySnapshot{token: "12345678", data: data, until: time.Now().Add(time.Minute)}
	var got []byte
	for len(got) < len(data) {
		offset := strconv.FormatInt(int64(len(got)), 36)
		response := historyChunk(snapshot, snapshot.token, offset, "20", time.Now())
		prefix := "h:p:" + snapshot.token + ":" + offset + ":"
		if len(response) > 20 || !strings.HasPrefix(response, prefix) {
			t.Fatalf("chunk: %q", response)
		}
		chunk, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(response, prefix))
		if err != nil || len(chunk) == 0 {
			t.Fatalf("decode: %q %v", response, err)
		}
		got = append(got, chunk...)
	}
	if string(got) != string(data) {
		t.Fatalf("got %q", got)
	}
	if got := historyChunk(snapshot, "bad", "0", "20", time.Now()); got != "h:x:session" {
		t.Fatal(got)
	}
	if got := historyChunk(snapshot, snapshot.token, "0", "19", time.Now()); got != "h:x:budget" {
		t.Fatal(got)
	}
}

func TestHistoryRPCDisconnectDropsLateResponse(t *testing.T) {
	s, mr := newVersionPushService(t)
	s.destIPC = s.ipc
	_ = mr.Set("trip:history:ready", "1")
	release := make(chan struct{})
	requests := startCallServer(t, mr, "trip:history:rpc", func(env destinationEnvelope) []byte {
		<-release
		return []byte(`{"ok":true,"payload":{"trips":[]}}`)
	})
	done := make(chan struct{})
	request := base64.RawURLEncoding.EncodeToString([]byte(`{"limit":1}`))
	go func() { s.handleHistoryCommand("start:l:" + request); close(done) }()
	<-requests
	s.clearHistorySnapshot()
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not finish")
	}
	if s.historySnapshot != nil || len(s.usock.(*mockUSOCK).messages) != 0 {
		t.Fatal("late response escaped disconnected session")
	}
}

func TestHistoryDisconnectDropsQueuedChunk(t *testing.T) {
	s, _ := newVersionPushService(t)
	oldExpiry := time.Now().Add(time.Minute)
	s.historySnapshot = &historySnapshot{token: "12345678", data: []byte(`{"trips":[]}`), until: oldExpiry}
	s.extRespMu.Lock()
	done := make(chan struct{})
	go func() { s.handleHistoryCommand("get:12345678:0:20"); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.historyMu.Lock()
		queued := s.historySnapshot.until.After(oldExpiry)
		s.historyMu.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			s.extRespMu.Unlock()
			t.Fatal("chunk not queued")
		}
		time.Sleep(time.Millisecond)
	}
	s.clearHistorySnapshot()
	s.extRespMu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("queued chunk did not finish")
	}
	if len(s.usock.(*mockUSOCK).messages) != 0 {
		t.Fatal("stale chunk was sent")
	}
}

func TestHistoryRPCSnapshot(t *testing.T) {
	s, mr := newVersionPushService(t)
	s.destIPC = s.ipc
	_ = mr.Set("trip:history:ready", "1")
	requests := startCallServer(t, mr, "trip:history:rpc", func(env destinationEnvelope) []byte {
		return []byte(`{"ok":true,"payload":{"trips":[{"id":"abc"}]}}`)
	})
	request := base64.RawURLEncoding.EncodeToString([]byte(`{"limit":1}`))
	s.handleHistoryCommand("start:l:" + request)
	response := routeResponse(t, s.usock.(*mockUSOCK))
	fields := strings.Split(response, ":")
	if len(fields) != 4 || fields[0] != "h" || fields[1] != "s" {
		t.Fatalf("start: %q", response)
	}
	if env := <-requests; env.Method != "history.list" {
		t.Fatalf("method: %s", env.Method)
	}
	s.handleHistoryCommand("get:" + fields[2] + ":0:20")
	if got := routeResponse(t, s.usock.(*mockUSOCK)); !strings.HasPrefix(got, "h:p:") || len(got) > 20 {
		t.Fatal(got)
	}
	s.clearHistorySnapshot()
	s.handleHistoryCommand("get:" + fields[2] + ":0:20")
	if got := routeResponse(t, s.usock.(*mockUSOCK)); got != "h:x:session" {
		t.Fatal(got)
	}
}
