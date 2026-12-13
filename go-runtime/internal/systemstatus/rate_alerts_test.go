package systemstatus

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestSwapRateNeedsTwoMonotonicSamples(t *testing.T) {
	at := time.Unix(1800000000, 0).UTC()
	later := at.Add(time.Minute)
	previous := Snapshot{SampledAt: &at, Swap: availableSection(SwapInfo{Sin: 100, Sout: 200})}
	current := Snapshot{SampledAt: &later, Swap: availableSection(SwapInfo{Sin: 100 + uint64(os.Getpagesize())*50*60, Sout: 200})}
	if high, known := swapPressure(current, previous); !high || !known {
		t.Fatal("rate threshold lost")
	}
	if _, known := swapPressure(current, Snapshot{}); known {
		t.Fatal("first sample fabricated rate")
	}
	current.Swap.Value.Sin = 1
	if _, known := swapPressure(current, previous); known {
		t.Fatal("counter reset fabricated rate")
	}
	current.SampledAt = &at
	if _, known := swapPressure(current, previous); known {
		t.Fatal("duplicate sample fabricated rate")
	}
}

func TestPowerBitsPreserveCurrentAndSinceBootSemantics(t *testing.T) {
	for _, item := range []struct {
		flags uint64
		codes []string
	}{
		{0, nil}, {1, []string{"undervoltage_now"}}, {0x10000, []string{"undervoltage_seen"}},
		{0x10001, []string{"undervoltage_now"}}, {0xe, []string{"throttled_now"}},
	} {
		alerts := platformAlerts(Snapshot{Power: availableSection(PowerInfo{Flags: item.flags})})
		if len(alerts) != len(item.codes) {
			t.Fatalf("flags=%x alerts=%v", item.flags, alerts)
		}
		for i, code := range item.codes {
			if alerts[i].Code != code {
				t.Fatal(alerts)
			}
		}
	}
	if alerts := platformAlerts(Snapshot{Power: unavailableSection[PowerInfo]("unsupported")}); len(alerts) != 0 {
		t.Fatal("unsupported power fabricated alert")
	}
}

func TestSwapPressureRequiresThreeDistinctHighRateSamples(t *testing.T) {
	sampler := &Sampler{interval: 30 * time.Second}
	start := time.Unix(1800000000, 0).UTC()
	previous := Snapshot{SampledAt: &start, Swap: availableSection(SwapInfo{})}
	for i := 1; i <= 3; i++ {
		at := start.Add(time.Duration(i) * 30 * time.Second)
		current := Snapshot{SampledAt: &at, Swap: availableSection(SwapInfo{Sin: uint64(i) * uint64(os.Getpagesize()) * 60 * 30})}
		sampler.current = &previous
		sampler.addRateAlerts(&current)
		if len(current.Alerts) != 0 && i < 3 || len(current.Alerts) != 1 && i == 3 {
			t.Fatalf("sample %d: %v", i, current.Alerts)
		}
		previous = current
	}
}

func TestUplinkLinkFlapAndPacketLossDetectionDebouncesSingleBlipAndFiresOnSustainedFaults(t *testing.T) {
	u64 := func(v uint64) *uint64 { return &v }
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	t.Run("single reconnect bounce never fires false positive", func(t *testing.T) {
		sampler := &Sampler{interval: 30 * time.Second}
		samples := []uint64{4, 6, 6, 6, 6}
		for idx, cc := range samples {
			at := start.Add(time.Duration(idx) * 30 * time.Second)
			snap := Snapshot{
				SampledAt:    &at,
				DefaultRoute: availableSection(RouteInfo{Primary: "wlan0"}),
				Network: availableSection(NetworkInfo{Interfaces: []NetworkInterface{{
					Name: "wlan0", OperState: "up", CarrierChanges: u64(cc), IOAvailable: true, PacketsRecv: uint64(idx+1) * 500,
				}}}),
			}
			sampler.addRateAlerts(&snap)
			copy := cloneSnapshot(snap)
			sampler.current = &copy
			for _, alert := range snap.Alerts {
				if alert.Code == "network_link_flapping" || alert.Code == "network_packet_loss" {
					t.Fatalf("sample %d unexpectedly fired alert on single reconnect: %+v", idx, snap.Alerts)
				}
			}
		}
	})

	t.Run("repeated carrier flaps across multiple samples fire warning then critical and clear after window", func(t *testing.T) {
		sampler := &Sampler{interval: 30 * time.Second}
		carrierSeries := []uint64{4, 6, 8, 10, 14, 16, 16}
		var severities []string
		var at time.Time
		for idx, cc := range carrierSeries {
			at = start.Add(time.Duration(idx) * 30 * time.Second)
			snap := Snapshot{
				SampledAt:    &at,
				DefaultRoute: availableSection(RouteInfo{Primary: "wlan0"}),
				Network: availableSection(NetworkInfo{Interfaces: []NetworkInterface{{
					Name: "wlan0", OperState: "up", CarrierChanges: u64(cc), IOAvailable: true, PacketsRecv: uint64(idx+1) * 500,
				}}}),
			}
			sampler.addRateAlerts(&snap)
			copy := cloneSnapshot(snap)
			sampler.current = &copy
			sev := ""
			for _, alert := range snap.Alerts {
				if alert.Code == "network_link_flapping" {
					sev = alert.Severity
				}
			}
			severities = append(severities, sev)
		}
		// idx 0: baseline ("")
		// idx 1: 1 flap, 1 sample ("")
		// idx 2: 2 flaps, 2 samples ("")
		// idx 3: 3 flaps, 3 samples ("warning")
		// idx 5: >=6 flaps, >=3 samples ("critical")
		if severities[0] != "" || severities[1] != "" || severities[2] != "" || severities[3] != "warning" || severities[5] != "critical" {
			t.Fatalf("unexpected flap alert progression: %v", severities)
		}
		// After 11 minutes of quiet samples, rolling 10m window clears the alert.
		quietAt := at.Add(11 * time.Minute)
		quietPrev := quietAt.Add(-30 * time.Second)
		prevSnap := *sampler.current
		prevSnap.SampledAt = &quietPrev
		sampler.current = &prevSnap
		quietSnap := Snapshot{
			SampledAt:    &quietAt,
			DefaultRoute: availableSection(RouteInfo{Primary: "wlan0"}),
			Network: availableSection(NetworkInfo{Interfaces: []NetworkInterface{{
				Name: "wlan0", OperState: "up", CarrierChanges: u64(16), IOAvailable: true, PacketsRecv: 9000,
			}}}),
		}
		sampler.addRateAlerts(&quietSnap)
		for _, alert := range quietSnap.Alerts {
			if alert.Code == "network_link_flapping" {
				t.Fatalf("expected network_link_flapping to clear after quiet window, got %+v", quietSnap.Alerts)
			}
		}
	})

	t.Run("wifi power-save style simultaneous multi-agent WSS drop bursts fire alert even when carrier stays up", func(t *testing.T) {
		var bursts uint64
		sampler := &Sampler{
			interval:      30 * time.Second,
			anomalySource: func(time.Time) LinkAnomalyCounters { return LinkAnomalyCounters{AgentBurstDrops: bursts} },
		}
		burstSchedule := []uint64{0, 1, 2, 3}
		var last Snapshot
		for idx, count := range burstSchedule {
			bursts = count
			at := start.Add(time.Duration(idx) * 30 * time.Second)
			snap := Snapshot{
				SampledAt:    &at,
				DefaultRoute: availableSection(RouteInfo{Primary: "wlan0"}),
				Network: availableSection(NetworkInfo{Interfaces: []NetworkInterface{{
					Name: "wlan0", OperState: "up", CarrierChanges: u64(4), IOAvailable: true, PacketsRecv: uint64(idx+1) * 1000,
				}}}),
			}
			sampler.addRateAlerts(&snap)
			copy := cloneSnapshot(snap)
			sampler.current = &copy
			last = snap
		}
		if last.Uplink.State != SectionAvailable || last.Uplink.Value == nil ||
			last.Uplink.Value.AgentBurstDropsWindow != 3 || last.Uplink.Value.StatusCode != "network_link_flapping" {
			t.Fatalf("expected uplink burst metrics and status_code, got %+v", last.Uplink)
		}
		found := false
		for _, alert := range last.Alerts {
			if alert.Code == "network_link_flapping" && alert.Scope == "host.network" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected network_link_flapping alert from multi-agent WSS bursts, got %+v", last.Alerts)
		}
	})

	t.Run("sustained packet drops require 3 consecutive samples", func(t *testing.T) {
		sampler := &Sampler{interval: 30 * time.Second}
		for idx := 0; idx <= 3; idx++ {
			at := start.Add(time.Duration(idx) * 30 * time.Second)
			snap := Snapshot{
				SampledAt:    &at,
				DefaultRoute: availableSection(RouteInfo{Primary: "eth0"}),
				Network: availableSection(NetworkInfo{Interfaces: []NetworkInterface{{
					Name: "eth0", OperState: "up", IOAvailable: true,
					PacketsRecv: uint64(idx) * 500, DropsIn: uint64(idx) * 90,
				}}}),
			}
			sampler.addRateAlerts(&snap)
			copy := cloneSnapshot(snap)
			sampler.current = &copy
			hasLoss := false
			for _, alert := range snap.Alerts {
				if alert.Code == "network_packet_loss" {
					hasLoss = true
				}
			}
			if idx < 3 && hasLoss {
				t.Fatalf("sample %d fired network_packet_loss before 3 consecutive samples", idx)
			}
			if idx == 3 && !hasLoss {
				t.Fatalf("sample 3 did not fire network_packet_loss: alerts=%+v uplink=%+v", snap.Alerts, snap.Uplink)
			}
		}
	})
}

func TestInterfaceThroughputRatesExposeRxBpsAndTxBps(t *testing.T) {
	sampler := &Sampler{interval: 30 * time.Second}
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Second)
	t2 := t1.Add(10 * time.Second)

	snap0 := Snapshot{
		SampledAt: &t0,
		Network: availableSection(NetworkInfo{Interfaces: []NetworkInterface{
			{Name: "eth0", IOAvailable: true, BytesRecv: 1000, BytesSent: 2000},
		}}),
	}
	sampler.addRateAlerts(&snap0)
	copy0 := cloneSnapshot(snap0)
	sampler.current = &copy0

	snap1 := Snapshot{
		SampledAt: &t1,
		Network: availableSection(NetworkInfo{Interfaces: []NetworkInterface{
			{Name: "eth0", IOAvailable: true, BytesRecv: 1000 + 25000, BytesSent: 2000 + 12500},
		}}),
	}
	sampler.addRateAlerts(&snap1)
	copy1 := cloneSnapshot(snap1)
	sampler.current = &copy1

	raw, err := json.Marshal(snap1.Network.Value.Interfaces[0])
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["rx_bps"] != float64(2500) || decoded["tx_bps"] != float64(1250) {
		t.Fatalf("unexpected rates JSON=%s", raw)
	}

	// Counter reset (wrap/reconnect) must not produce negative or bogus huge rates.
	snap2 := Snapshot{
		SampledAt: &t2,
		Network: availableSection(NetworkInfo{Interfaces: []NetworkInterface{
			{Name: "eth0", IOAvailable: true, BytesRecv: 100, BytesSent: 50},
		}}),
	}
	sampler.addRateAlerts(&snap2)
	raw2, _ := json.Marshal(snap2.Network.Value.Interfaces[0])
	var decoded2 map[string]any
	_ = json.Unmarshal(raw2, &decoded2)
	if decoded2["rx_bps"] != float64(0) || decoded2["tx_bps"] != float64(0) {
		t.Fatalf("counter reset produced non-zero rate JSON=%s", raw2)
	}
}
