package systemstatus

import (
	"os"
	"time"
)

const uplinkFlapWindow = 10 * time.Minute

type uplinkSampleObservation struct {
	at           time.Time
	linkFlaps    int
	routeChanges int
	agentBursts  int
	modemFlaps   int
}

// Ported from MDD sysinfo.swap_paging_rate and main._sustained_alerts.
// The counters are bytes, so use the actual host page size rather than
// assuming 4096-byte pages on every supported machine.
func swapPressure(current, previous Snapshot) (bool, bool) {
	if current.SampledAt == nil || previous.SampledAt == nil ||
		current.Swap.State != SectionAvailable || previous.Swap.State != SectionAvailable ||
		current.Swap.Value == nil || previous.Swap.Value == nil {
		return false, false
	}
	elapsed := current.SampledAt.Sub(*previous.SampledAt).Seconds()
	if elapsed <= 0 || elapsed > 120 {
		return false, false
	}
	now, before := current.Swap.Value, previous.Swap.Value
	if now.Sin < before.Sin || now.Sout < before.Sout {
		return false, false
	}
	rate := (float64(now.Sin-before.Sin) + float64(now.Sout-before.Sout)) / float64(os.Getpagesize()) / elapsed
	return rate >= 50, true
}

func (sampler *Sampler) addRateAlerts(result *Snapshot) {
	previous := sampler.Snapshot(*result.SampledAt)
	if !previous.Stale && previous.DefaultRoute.State == SectionAvailable && result.DefaultRoute.State == SectionAvailable && previous.DefaultRoute.Value != nil && result.DefaultRoute.Value != nil && previous.DefaultRoute.Value.Primary != result.DefaultRoute.Value.Primary {
		result.Alerts = append(result.Alerts, Alert{Severity: "warning", Code: "default_route_changed", Scope: "host.default_route"})
	}
	updateNetworkRates(result, previous)
	sampler.updateUplinkHealth(result, previous)
	high, known := swapPressure(*result, previous)
	result.SwapRateKnown = known
	if !known || !high {
		sampler.swapPressureStreak = 0
		return
	}
	count := sampler.swapPressureStreak + 1
	if count > 3 {
		count = 3
	}
	sampler.swapPressureStreak = count
	if count >= 3 {
		result.Alerts = append(result.Alerts, Alert{Severity: "warning", Code: "swap_pressure", Scope: "host.swap"})
	}
}

func (sampler *Sampler) updateUplinkHealth(result *Snapshot, previous Snapshot) {
	if result.SampledAt == nil {
		return
	}
	sampler.mu.RLock()
	anomalySource := sampler.anomalySource
	sampler.mu.RUnlock()

	hasNetwork := result.Network.State == SectionAvailable && result.Network.Value != nil
	hasRoute := result.DefaultRoute.State == SectionAvailable && result.DefaultRoute.Value != nil
	if !hasNetwork && !hasRoute && anomalySource == nil {
		return
	}
	now := result.SampledAt.UTC()
	cutoff := now.Add(-uplinkFlapWindow)
	kept := sampler.uplinkHistory[:0]
	for _, entry := range sampler.uplinkHistory {
		if !entry.at.Before(cutoff) {
			kept = append(kept, entry)
		}
	}
	sampler.uplinkHistory = kept

	primary := primaryUplinkInterface(*result)
	currIface, hasCurrIface := findNetworkInterface(result.Network, primary)
	prevIface, hasPrevIface := findNetworkInterface(previous.Network, primary)

	var errorsPerSec, lossPct float64
	if !previous.Stale && previous.SampledAt != nil && now.After(*previous.SampledAt) {
		routeDelta := 0
		if previous.DefaultRoute.State == SectionAvailable && hasRoute &&
			previous.DefaultRoute.Value != nil && previous.DefaultRoute.Value.Primary != result.DefaultRoute.Value.Primary {
			routeDelta = 1
		}
		carrierFlaps := 0
		if hasCurrIface && hasPrevIface && currIface.Name == prevIface.Name &&
			currIface.CarrierChanges != nil && prevIface.CarrierChanges != nil &&
			*currIface.CarrierChanges > *prevIface.CarrierChanges {
			rawDelta := *currIface.CarrierChanges - *prevIface.CarrierChanges
			flaps := int((rawDelta + 1) / 2)
			if flaps > 16 {
				flaps = 16
			}
			carrierFlaps = flaps
		}
		agentBursts, modemFlaps := 0, 0
		if anomalySource != nil {
			counters := anomalySource(now)
			if sampler.hasPrevAnomaly {
				if counters.AgentBurstDrops >= sampler.prevAnomaly.AgentBurstDrops {
					agentBursts = int(minUint64(16, counters.AgentBurstDrops-sampler.prevAnomaly.AgentBurstDrops))
				}
				if counters.ModemFlaps >= sampler.prevAnomaly.ModemFlaps {
					modemFlaps = int(minUint64(16, counters.ModemFlaps-sampler.prevAnomaly.ModemFlaps))
				}
			}
			sampler.prevAnomaly = counters
			sampler.hasPrevAnomaly = true
		}
		sampler.uplinkHistory = append(sampler.uplinkHistory, uplinkSampleObservation{
			at: now, linkFlaps: carrierFlaps, routeChanges: routeDelta,
			agentBursts: agentBursts, modemFlaps: modemFlaps,
		})
		if len(sampler.uplinkHistory) > 64 {
			sampler.uplinkHistory = append([]uplinkSampleObservation(nil), sampler.uplinkHistory[len(sampler.uplinkHistory)-64:]...)
		}

		elapsed := now.Sub(*previous.SampledAt).Seconds()
		if elapsed > 0 && elapsed <= 120 && hasCurrIface && hasPrevIface &&
			currIface.Name == prevIface.Name && currIface.IOAvailable && prevIface.IOAvailable &&
			currIface.PacketsRecv >= prevIface.PacketsRecv && currIface.PacketsSent >= prevIface.PacketsSent &&
			currIface.ErrorsIn >= prevIface.ErrorsIn && currIface.ErrorsOut >= prevIface.ErrorsOut &&
			currIface.DropsIn >= prevIface.DropsIn && currIface.DropsOut >= prevIface.DropsOut {
			pktDelta := (currIface.PacketsRecv - prevIface.PacketsRecv) + (currIface.PacketsSent - prevIface.PacketsSent)
			badDelta := (currIface.ErrorsIn - prevIface.ErrorsIn) + (currIface.ErrorsOut - prevIface.ErrorsOut) +
				(currIface.DropsIn - prevIface.DropsIn) + (currIface.DropsOut - prevIface.DropsOut)
			errorsPerSec = round(float64(badDelta)/elapsed, 2)
			if pktDelta+badDelta > 0 {
				lossPct = round(100*float64(badDelta)/float64(pktDelta+badDelta), 2)
			}
			if badDelta >= 30 && (errorsPerSec >= 2.0 || lossPct >= 5.0) {
				if sampler.networkLossStreak < 3 {
					sampler.networkLossStreak++
				}
				if badDelta >= 100 && errorsPerSec >= 10.0 && lossPct >= 20.0 {
					if sampler.networkCritLossStreak < 3 {
						sampler.networkCritLossStreak++
					}
				} else {
					sampler.networkCritLossStreak = 0
				}
			} else {
				sampler.networkLossStreak = 0
				sampler.networkCritLossStreak = 0
			}
		} else {
			sampler.networkLossStreak = 0
			sampler.networkCritLossStreak = 0
		}
		sampler.uplinkBaselineKnown = true
	} else if anomalySource != nil && !sampler.hasPrevAnomaly {
		sampler.prevAnomaly = anomalySource(now)
		sampler.hasPrevAnomaly = true
	}

	var linkFlapsSum, routeSum, burstSum, modemSum, disturbed int
	for _, entry := range sampler.uplinkHistory {
		linkFlapsSum += entry.linkFlaps
		routeSum += entry.routeChanges
		burstSum += entry.agentBursts
		modemSum += entry.modemFlaps
		if entry.linkFlaps+entry.routeChanges+entry.agentBursts+entry.modemFlaps > 0 {
			disturbed++
		}
	}
	totalFlapScore := linkFlapsSum + routeSum + burstSum + modemSum/2
	if disturbed >= 2 && (totalFlapScore >= 3 || modemSum >= 4) {
		sampler.uplinkFlapActive = true
	} else if sampler.uplinkFlapActive && disturbed >= 1 && totalFlapScore >= 2 {
		sampler.uplinkFlapActive = true
	} else {
		sampler.uplinkFlapActive = false
	}

	info := UplinkInfo{
		PrimaryInterface:       primary,
		StatusCode:             "healthy",
		LinkFlapsWindow:        linkFlapsSum,
		RouteChangesWindow:     routeSum,
		AgentBurstDropsWindow:  burstSum,
		ModemFlapsWindow:       modemSum,
		DisturbedSamplesWindow: disturbed,
		PacketErrorsPerSecond:  errorsPerSec,
		PacketLossPercent:      lossPct,
	}
	if hasCurrIface {
		info.OperState = currIface.OperState
		if currIface.CarrierChanges != nil {
			cc := *currIface.CarrierChanges
			info.CarrierChangesTotal = &cc
		}
	}
	switch {
	case !sampler.uplinkBaselineKnown:
		info.StatusCode = "warming_up"
	case sampler.uplinkFlapActive:
		info.StatusCode = "network_link_flapping"
	case sampler.networkLossStreak >= 3:
		info.StatusCode = "network_packet_loss"
	}
	result.Uplink = availableSection(info)

	if sampler.uplinkFlapActive {
		severity := "warning"
		if disturbed >= 3 && totalFlapScore >= 6 {
			severity = "critical"
		}
		result.Alerts = append(result.Alerts, Alert{Severity: severity, Code: "network_link_flapping", Scope: "host.network"})
	}
	if sampler.networkLossStreak >= 3 {
		severity := "warning"
		if sampler.networkCritLossStreak >= 3 {
			severity = "critical"
		}
		result.Alerts = append(result.Alerts, Alert{Severity: severity, Code: "network_packet_loss", Scope: "host.network"})
	}
}

func primaryUplinkInterface(snapshot Snapshot) string {
	if snapshot.DefaultRoute.State == SectionAvailable && snapshot.DefaultRoute.Value != nil && snapshot.DefaultRoute.Value.Primary != "" {
		return snapshot.DefaultRoute.Value.Primary
	}
	if snapshot.Network.State == SectionAvailable && snapshot.Network.Value != nil && len(snapshot.Network.Value.Interfaces) > 0 {
		return snapshot.Network.Value.Interfaces[0].Name
	}
	return ""
}

func findNetworkInterface(section Section[NetworkInfo], name string) (NetworkInterface, bool) {
	if section.State != SectionAvailable || section.Value == nil || name == "" {
		return NetworkInterface{}, false
	}
	for _, current := range section.Value.Interfaces {
		if current.Name == name {
			return current, true
		}
	}
	return NetworkInterface{}, false
}

func updateNetworkRates(result *Snapshot, previous Snapshot) {
	if result.SampledAt == nil || previous.Stale || previous.SampledAt == nil ||
		result.Network.State != SectionAvailable || previous.Network.State != SectionAvailable ||
		result.Network.Value == nil || previous.Network.Value == nil {
		return
	}
	elapsed := result.SampledAt.Sub(*previous.SampledAt).Seconds()
	if elapsed <= 0 || elapsed > 120 {
		return
	}
	prevByName := make(map[string]NetworkInterface, len(previous.Network.Value.Interfaces))
	for _, iface := range previous.Network.Value.Interfaces {
		prevByName[iface.Name] = iface
	}
	for idx := range result.Network.Value.Interfaces {
		curr := &result.Network.Value.Interfaces[idx]
		curr.RxBytesPerSec, curr.TxBytesPerSec = 0, 0
		if !curr.IOAvailable {
			continue
		}
		prev, ok := prevByName[curr.Name]
		if !ok || !prev.IOAvailable {
			continue
		}
		if curr.BytesRecv >= prev.BytesRecv {
			curr.RxBytesPerSec = round(float64(curr.BytesRecv-prev.BytesRecv)/elapsed, 2)
		}
		if curr.BytesSent >= prev.BytesSent {
			curr.TxBytesPerSec = round(float64(curr.BytesSent-prev.BytesSent)/elapsed, 2)
		}
	}
}

func minUint64(left, right uint64) uint64 {
	if left < right {
		return left
	}
	return right
}
