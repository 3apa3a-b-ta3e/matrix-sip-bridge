package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"time"
)

// What Element Call (0.26, compatibility mode) and lk-jwt-service agree on; see
// docs/DESIGN.md ("What makes it possible"). Tested with Element Web and Element X.

const callMemberType = "org.matrix.msc3401.call.member"

// LiveKitRoom is the LiveKit room of a Matrix room's call: base64 (no padding) of SHA-256 of the
// JSON array [room ID, "m.call#room"], as lk-jwt-service names it since 0.10 (whichever spelling the
// client sends; 0.9 used "m.call#ROOM"). Any other name is a room that doesn't exist: livekit-sip
// then fails with "update room failed: not found".
func LiveKitRoom(roomID string) string {
	data, _ := json.Marshal([]string{roomID, "m.call#room"})
	sum := sha256.Sum256(data)
	return base64.RawStdEncoding.EncodeToString(sum[:])
}

// Identity is the LiveKit identity Element Call expects for a member's state event.
func Identity(userID, deviceID string) string { return userID + ":" + deviceID }

// MembershipStateKey is the state key of a member's call membership.
func MembershipStateKey(userID, deviceID string) string {
	return "_" + userID + "_" + deviceID + "_m.call"
}

// MembershipContent is a call membership as Element Call publishes it, for a ghost's device. It expires
// this long after created, or after the event itself if that's zero (the first version, as in CallMember).
func MembershipContent(roomID, userID, deviceID, serviceURL string, expires time.Duration, created time.Time) map[string]any {
	content := map[string]any{
		"application":   "m.call",
		"call_id":       "",
		"scope":         "m.room",
		"device_id":     deviceID,
		"membershipID":  Identity(userID, deviceID),
		"expires":       expires.Milliseconds(),
		"m.call.intent": "audio",
		"focus_active":  map[string]any{"type": "livekit", "focus_selection": "multi_sfu"},
		"foci_preferred": []any{map[string]any{
			"type": "livekit", "livekit_service_url": serviceURL, "livekit_alias": roomID,
		}},
	}
	if !created.IsZero() {
		content["created_ts"] = created.UnixMilli()
	}
	return content
}

// IsActiveMembership tells a member in the call (device_id and a focus) from one who left ({}).
func IsActiveMembership(content map[string]any) bool {
	dev, _ := content["device_id"].(string)
	_, focus := content["focus_active"]
	return dev != "" && focus
}

// CallMember is one call membership event. Its times are the homeserver's, whose clock may differ
// from the bridge's: Timestamp (origin_server_ts), and Age, how long ago that was.
type CallMember struct {
	StateKey  string
	Content   map[string]any
	Timestamp int64 // milliseconds
	Age       time.Duration
}

func number(v any) (int64, bool) {
	f, ok := v.(float64) // how encoding/json reads numbers
	return int64(f), ok
}

// created is when the member joined the call: a client repeats created_ts in every later version
// of its membership, and leaves it out of the first.
func (m CallMember) created() int64 {
	if ts, ok := number(m.Content["created_ts"]); ok {
		return ts
	}
	return m.Timestamp
}

// refresh: a later version of a membership, not the join itself.
func (m CallMember) refresh() bool {
	return m.Timestamp-m.created() > staleJoin.Milliseconds()
}

// expired: nobody counts this membership any more.
func (m CallMember) expired() bool {
	expires, ok := number(m.Content["expires"])
	return ok && m.Timestamp > 0 && m.created()+expires < m.Timestamp+m.Age.Milliseconds()
}
