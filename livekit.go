package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/twitchtv/twirp"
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
		//lint:ignore SA1019 older versions of LiveKit don't know its successor, and newer ones take both
		PlayDialtone:      true,
		WaitUntilAnswered: true,
		RingingTimeout:    durationpb.New(r.Ring),
	}
	if r.MaxLength > 0 {
		req.MaxCallDuration = durationpb.New(r.MaxLength)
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
// for the bridge's own SIP side (registration mode: the Matrix user, whose account calls, and the
// call's one-time name, which shows that the bridge asked for it).
func dialHeaders(r DialRequest) map[string]string {
	h := map[string]string{}
	if r.Extension != "" {
		h["X-Matrix-Extension"] = r.Extension
	}
	if r.User != "" && !r.Pickup {
		h["X-Matrix-User"] = r.User
	}
	if r.CallID != "" {
		h[callIDHeader] = r.CallID
	}
	return h
}

const callIDHeader = "X-Matrix-Call"

// noSIPServer: LiveKit found no livekit-sip to take the request (nothing was dialled).
func noSIPServer(err error) bool {
	return strings.Contains(err.Error(), "no response from servers")
}

func (c *lkClient) Present(ctx context.Context, room, identity string) (phone, others bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, lkTimeout)
	defer cancel()
	resp, err := c.rooms.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: room})
	var te twirp.Error
	if errors.As(err, &te) && te.Code() == twirp.NotFound { // the room is gone, and everyone in it
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	for _, p := range resp.GetParticipants() {
		switch {
		case p.GetIdentity() == identity:
			phone = true
		case p.GetState() != livekit.ParticipantInfo_DISCONNECTED:
			others = true
		}
	}
	return phone, others, nil
}

// lkTimeout bounds LiveKit's quick requests.
const lkTimeout = 10 * time.Second

func (c *lkClient) ActiveRooms(ctx context.Context) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, lkTimeout)
	defer cancel()
	resp, err := c.rooms.ListRooms(ctx, &livekit.ListRoomsRequest{})
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range resp.GetRooms() {
		out[r.GetName()] = true
	}
	return out, nil
}

// Ping: LiveKit answers.
func (c *lkClient) Ping(ctx context.Context) error {
	_, err := c.rooms.ListRooms(ctx, &livekit.ListRoomsRequest{Names: []string{"-"}})
	return err
}

func (c *lkClient) Remove(ctx context.Context, room, identity string) error {
	ctx, cancel := context.WithTimeout(ctx, lkTimeout)
	defer cancel()
	_, err := c.rooms.RemoveParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room, Identity: identity})
	return err
}
