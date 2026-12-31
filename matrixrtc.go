package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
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

// MembershipContent is a call membership as Element Call publishes it, for a ghost's device.
func MembershipContent(roomID, userID, deviceID, serviceURL string, expiresMS int64) map[string]any {
	return map[string]any{
		"application":   "m.call",
		"call_id":       "",
		"scope":         "m.room",
		"device_id":     deviceID,
		"membershipID":  Identity(userID, deviceID),
		"expires":       expiresMS,
		"m.call.intent": "audio",
		"focus_active":  map[string]any{"type": "livekit", "focus_selection": "multi_sfu"},
		"foci_preferred": []any{map[string]any{
			"type": "livekit", "livekit_service_url": serviceURL, "livekit_alias": roomID,
		}},
	}
}

// IsActiveMembership tells a member in the call (device_id and a focus) from one who left ({}).
func IsActiveMembership(content map[string]any) bool {
	dev, _ := content["device_id"].(string)
	_, focus := content["focus_active"]
	return dev != "" && focus
}
