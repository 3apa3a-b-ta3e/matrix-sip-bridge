package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"google.golang.org/protobuf/types/known/durationpb"
)

type lkClient struct {
	sip      *lksdk.SIPClient
	rooms    *lksdk.RoomServiceClient
	trunkID  string // calls out
	pickupID string // the pickup leg of calls in (registration mode: the trunk to the bridge)
}

func newLiveKit(ctx context.Context, cfg *Config) (*lkClient, error) {
	c := &lkClient{
		sip:   lksdk.NewSIPClient(cfg.LiveKit.URL, cfg.LiveKit.APIKey, cfg.livekitSecret),
		rooms: lksdk.NewRoomServiceClient(cfg.LiveKit.URL, cfg.LiveKit.APIKey, cfg.livekitSecret),
	}
	resp, err := c.sip.ListSIPOutboundTrunk(ctx, &livekit.ListSIPOutboundTrunkRequest{})
	if err != nil {
		return nil, fmt.Errorf("listing LiveKit's outbound trunks: %w", err)
	}
	for _, t := range resp.GetItems() {
		if t.GetName() == cfg.LiveKit.OutboundTrunk {
			c.trunkID = t.GetSipTrunkId()
		}
		if t.GetName() == cfg.LiveKit.PickupTrunk {
			c.pickupID = t.GetSipTrunkId()
		}
	}
	for name, id := range map[string]string{cfg.LiveKit.OutboundTrunk: c.trunkID, cfg.LiveKit.PickupTrunk: c.pickupID} {
		if id == "" {
			return nil, fmt.Errorf("no outbound trunk named %q in LiveKit", name)
		}
	}
	return c, nil
}

func (c *lkClient) Dial(ctx context.Context, r DialRequest) error {
	trunk := c.trunkID
	if r.Pickup {
		trunk = c.pickupID
	}
	req := &livekit.CreateSIPParticipantRequest{
		SipTrunkId:          trunk,
		SipCallTo:           r.To,
		RoomName:            r.Room,
		ParticipantIdentity: r.Identity,
		ParticipantName:     r.Name,
		Headers:             dialHeaders(r),
		PlayDialtone:        true,
		WaitUntilAnswered:   true,
		RingingTimeout:      durationpb.New(r.Ring),
	}
	// LiveKit answers "unavailable: no response from servers" within a second when no livekit-sip
	// claimed the request on its bus (seen on the first request after LiveKit restarted): cheap
	// to try again while the user waits in the call
	var err error
	for attempt := 1; ; attempt++ {
		_, err = c.sip.CreateSIPParticipant(ctx, req)
		if err == nil || attempt == dialAttempts || !noSIPServer(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(dialRetryAfter):
		}
	}
}

var (
	dialAttempts   = 3
	dialRetryAfter = time.Second
)

// dialHeaders: who is calling, for the PBX's from-livekit context (ARI mode: the extension) and
// for the bridge's own SIP side (registration mode: the Matrix user, whose account calls).
func dialHeaders(r DialRequest) map[string]string {
	h := map[string]string{}
	if r.Extension != "" {
		h["X-Matrix-Extension"] = r.Extension
	}
	if r.User != "" && !r.Pickup {
		h["X-Matrix-User"] = r.User
	}
	return h
}

// noSIPServer: LiveKit found no livekit-sip to take the request (nothing was dialled).
func noSIPServer(err error) bool {
	return strings.Contains(err.Error(), "no response from servers")
}

func (c *lkClient) Present(ctx context.Context, room, identity string) (bool, error) {
	resp, err := c.rooms.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: room})
	if err != nil {
		return false, err
	}
	for _, p := range resp.GetParticipants() {
		if p.GetIdentity() == identity {
			return true, nil
		}
	}
	return false, nil
}

func (c *lkClient) Remove(ctx context.Context, room, identity string) error {
	_, err := c.rooms.RemoveParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room, Identity: identity})
	return err
}
