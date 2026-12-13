package core

import (
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultWSSWakeDebounce = 100 * time.Millisecond
	defaultWSSWatchEvery   = 5 * time.Second
)

type wssWakeHub struct {
	server *Server

	mu          sync.Mutex
	debounce    time.Duration
	watchEvery  time.Duration
	subscribers map[chan struct{}]struct{}
	timer       *time.Timer
	watchStop   chan struct{}
	watchDone   chan struct{}
	broadcasts  atomic.Uint64
}

func newWSSWakeHub(server *Server) *wssWakeHub {
	return &wssWakeHub{
		server:      server,
		debounce:    defaultWSSWakeDebounce,
		watchEvery:  defaultWSSWatchEvery,
		subscribers: make(map[chan struct{}]struct{}),
	}
}

func (s *Server) ensureWakeHub() *wssWakeHub {
	if s.wake != nil {
		return s.wake
	}
	return nil
}

// NotifyStateChanged invalidates cached mobile snapshots and wakes active
// browser and mobile WebSocket subscribers after a state mutation.
func (s *Server) NotifyStateChanged() {
	if s == nil {
		return
	}
	s.notifyWSSSubscribers()
}

// notifyWSSSubscribers invalidates the 1-second mobile snapshot cache and
// schedules a coalesced (100 ms debounced) broadcast wake for all active
// /v1/browser/ws and /v1/mobile/ws subscribers.
func (s *Server) notifyWSSSubscribers() {
	s.invalidateMobileSnapshot()
	hub := s.ensureWakeHub()
	if hub == nil {
		return
	}
	hub.trigger()
}

func (s *Server) invalidateMobileSnapshot() {
	s.mobileMu.Lock()
	s.mobileAt = time.Time{}
	s.mobileMu.Unlock()
}

func (s *Server) subscribeWSS() (<-chan struct{}, func()) {
	hub := s.ensureWakeHub()
	if hub == nil {
		ch := make(chan struct{})
		return ch, func() {}
	}
	return hub.subscribe()
}

func (hub *wssWakeHub) subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	hub.mu.Lock()
	first := len(hub.subscribers) == 0
	hub.subscribers[ch] = struct{}{}
	if first && hub.watchEvery > 0 {
		stop := make(chan struct{})
		done := make(chan struct{})
		hub.watchStop = stop
		hub.watchDone = done
		go hub.watchLoop(stop, done)
	}
	hub.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			hub.mu.Lock()
			delete(hub.subscribers, ch)
			empty := len(hub.subscribers) == 0
			var stop chan struct{}
			var done chan struct{}
			if empty {
				if hub.timer != nil {
					hub.timer.Stop()
					hub.timer = nil
				}
				if hub.watchStop != nil {
					stop = hub.watchStop
					done = hub.watchDone
					hub.watchStop = nil
					hub.watchDone = nil
				}
			}
			hub.mu.Unlock()
			if stop != nil {
				close(stop)
				<-done
			}
		})
	}
}

func (hub *wssWakeHub) trigger() {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if len(hub.subscribers) == 0 {
		return
	}
	if hub.timer != nil {
		return
	}
	delay := hub.debounce
	if delay <= 0 {
		delay = defaultWSSWakeDebounce
	}
	hub.timer = time.AfterFunc(delay, hub.flush)
}

func (hub *wssWakeHub) flush() {
	// Always clear mobileAt BEFORE signaling subscribers so no woken reader can
	// observe a stale 1-second cached snapshot.
	if hub.server != nil {
		hub.server.invalidateMobileSnapshot()
	}
	hub.mu.Lock()
	hub.timer = nil
	if len(hub.subscribers) == 0 {
		hub.mu.Unlock()
		return
	}
	for ch := range hub.subscribers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	hub.broadcasts.Add(1)
	hub.mu.Unlock()
}

func (hub *wssWakeHub) watchLoop(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	if hub.server == nil {
		return
	}
	prev := hub.server.observeWakeFingerprint()
	ticker := time.NewTicker(hub.watchEvery)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			next := hub.server.observeWakeFingerprint()
			if next != prev {
				prev = next
				hub.server.notifyWSSSubscribers()
			}
		}
	}
}

// observeWakeFingerprint computes a lightweight, strictly read-only digest over
// Core's in-memory and bbolt-View state sources so out-of-band inbound SMS,
// incoming VoWiFi/Cellular calls, and policy/raw-mode transitions wake WSS
// subscribers without ever executing bbolt write transactions.
func (s *Server) observeWakeFingerprint() [sha256.Size]byte {
	hasher := sha256.New()
	writeString := func(tag, value string) {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(tag)))
		_, _ = hasher.Write(lenBuf[:])
		_, _ = hasher.Write([]byte(tag))
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(value)))
		_, _ = hasher.Write(lenBuf[:])
		_, _ = hasher.Write([]byte(value))
	}
	writeUint64 := func(tag string, value uint64) {
		var buf [8]byte
		writeString(tag, "")
		binary.BigEndian.PutUint64(buf[:], value)
		_, _ = hasher.Write(buf[:])
	}

	if s.messages != nil {
		if latest, err := s.messages.List("", 1); err == nil {
			writeUint64("msg_len", uint64(len(latest)))
			for _, rec := range latest {
				writeString("msg_id", rec.EventID)
				writeString("msg_line", rec.LineID)
				writeString("msg_kind", string(rec.Kind))
				writeUint64("msg_at", uint64(rec.ReceivedAt.UnixNano()))
			}
		}
	}
	if s.cellularCalls != nil {
		if calls, err := s.cellularCalls.IncomingCalls(); err == nil {
			writeUint64("cell_len", uint64(len(calls)))
			for _, call := range calls {
				writeString("cell_id", call.IncomingEventID)
				writeString("cell_state", call.State)
				writeUint64("cell_rev", call.Revision)
				if call.Actionable {
					writeString("cell_act", "1")
				} else {
					writeString("cell_act", "0")
				}
			}
		}
	}
	if s.replay != nil {
		projections := s.replay.Projections(s.now().UTC())
		writeUint64("lines_len", uint64(len(projections)))
		for _, line := range projections {
			writeString("line_id", line.LineID)
			for _, fact := range line.Facts {
				writeString("fact_layer", string(fact.Layer))
				writeString("fact_cond", string(fact.Condition))
				writeString("fact_code", fact.Code)
				writeString("fact_detail", fact.Detail)
				writeString("fact_gen", fact.Generation)
				writeUint64("fact_seq", fact.Sequence)
				if fact.Available {
					writeString("fact_avail", "1")
				} else {
					writeString("fact_avail", "0")
				}
				if fact.Fresh {
					writeString("fact_fresh", "1")
				} else {
					writeString("fact_fresh", "0")
				}
			}
		}
	}
	if s.catalog != nil {
		if snap, err := s.catalog.Snapshot(); err == nil {
			writeUint64("cat_rev", snap.Revision)
		}
		if raw, err := s.catalog.RawModemBindings(); err == nil {
			writeUint64("raw_rev", raw.Revision)
		}
	}
	if s.agents != nil {
		statuses := s.agents.Statuses()
		writeUint64("agents_len", uint64(len(statuses)))
		for _, st := range statuses {
			writeString("agent_id", st.AgentID)
			writeString("agent_gen", st.ProcessGeneration)
			writeString("agent_topo_rev", st.TopologyRevision)
			if st.Topology != nil {
				writeString("agent_rc", string(st.Topology.ReaderCondition))
				writeString("agent_mc", string(st.Topology.ModemCondition))
				writeUint64("agent_raw_rec", uint64(len(st.Topology.RawUSBRecoveries)))
				writeUint64("agent_raw_sess", uint64(len(st.Topology.RawUSBSessions)))
				for _, m := range st.Topology.Modems {
					writeString("modem_eq", m.EquipmentID)
					writeString("modem_cond", m.Condition)
					if m.Policy != nil {
						writeUint64("modem_pol_rev", m.Policy.Revision)
					}
				}
			}
		}
	}
	writeUint64("policy_ver", s.policyVersion.Load())

	var out [sha256.Size]byte
	copy(out[:], hasher.Sum(nil))
	return out
}
