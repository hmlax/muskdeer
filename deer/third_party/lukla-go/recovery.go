package orderclient

import (
	"context"

	pb "gitlab.com/himalaya/lukla-go/pb"
)

const (
	AdmissionPending   = "PENDING"
	AdmissionAccepted  = "ACCEPTED"
	AdmissionRejected  = "REJECTED"
	AdmissionUnknown   = "UNKNOWN"
	AdmissionMultiple  = "MULTIPLE"
	TradingEventStream = "OS_EVENTS_V1"
)

// QueryOrderOutcome reads durable admission evidence. An unknown result never
// authorizes a new submission; reuse an explicit request_id for retry safety.
func (c *Client) QueryOrderOutcome(ctx context.Context, req *pb.QueryOrderOutcomeRequest) (*pb.QueryOrderOutcomeResponse, error) {
	return call(c, ctx, func(ctx context.Context) (*pb.QueryOrderOutcomeResponse, error) {
		return c.api.QueryOrderOutcome(ctx, req)
	})
}

// GetTradingSnapshot reads orders, positions and their fund event sequence from
// one database snapshot. Establish and buffer the NATS subscription first.
func (c *Client) GetTradingSnapshot(ctx context.Context, req *pb.TradingSnapshotRequest) (*pb.TradingSnapshotResponse, error) {
	return call(c, ctx, func(ctx context.Context) (*pb.TradingSnapshotResponse, error) {
		return c.api.GetTradingSnapshot(ctx, req)
	})
}

// PublishConditionNotification durably accepts a condition trigger fact.
// Channels, localization and rendering belong to the consuming business system.
func (c *Client) PublishConditionNotification(ctx context.Context, req *pb.PublishConditionNotificationRequest) (*pb.PublishConditionNotificationResponse, error) {
	return call(c, ctx, func(ctx context.Context) (*pb.PublishConditionNotificationResponse, error) {
		return c.api.PublishConditionNotification(ctx, req)
	})
}

// ListConditionNotifications recovers permanent trigger evidence and broker
// publish confirmations, including records outside the retained NATS window.
func (c *Client) ListConditionNotifications(ctx context.Context, req *pb.ListConditionNotificationsRequest) (*pb.ListConditionNotificationsResponse, error) {
	return call(c, ctx, func(ctx context.Context) (*pb.ListConditionNotificationsResponse, error) {
		return c.api.ListConditionNotifications(ctx, req)
	})
}
