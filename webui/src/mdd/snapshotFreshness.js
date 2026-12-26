export const SNAPSHOT_MAX_AGE_MS = 75000

export function snapshotObservation(snapshot, receivedAt) {
  const observedAt = Date.parse(snapshot?.at || '')
  if (!Number.isFinite(observedAt)) return null
  if (snapshot?.projection === 'communication') {
    if (snapshot?.complete !== true || !Array.isArray(snapshot.instances)) return null
    return { receivedAt, observedAt, projection: 'communication' }
  }
  if (snapshot?.devices_available !== true || !Array.isArray(snapshot.devices)) return null
  return { receivedAt, observedAt, projection: 'admin' }
}

export function refreshObservationFromHeartbeat(observation, heartbeatAt, receivedAt) {
  if (!observation) return null
  const observedAt = Date.parse(heartbeatAt || '')
  if (!Number.isFinite(observedAt) || !Number.isFinite(receivedAt)) return observation
  return { receivedAt, observedAt }
}

export function snapshotIsFresh(observation, now) {
  if (!observation) return false
  const receivedAge = now - observation.receivedAt
  const observedAge = now - observation.observedAt
  return receivedAge >= 0 && receivedAge <= SNAPSHOT_MAX_AGE_MS &&
    observedAge >= -5000 && observedAge <= SNAPSHOT_MAX_AGE_MS
}

export function shouldSkipFallbackRefresh({ wsState, observation, now = Date.now() } = {}) {
  return wsState === 'connected' && snapshotIsFresh(observation, now)
}
